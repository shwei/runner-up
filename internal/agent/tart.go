package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/quote"
)

// tartProvider runs each job in a new tart clone of the place's image, deleted
// after the job. The image is macOS, or Linux when the place's guest is
// config.GuestLinux. The clone sees one folder of its Mac, read-only: the
// runner's release archive and this program for readings and the fork guard. Its
// guest agent runs the runner with `tart exec`, which hands it the one-time
// registration on its input, never in a command line. tart is the program its
// makers publish; runner-up only runs it.
//
// Apple's Virtualization framework runs at most two macOS virtual machines at
// once on a Mac. The coordinator counts its own clones and the macOS VMs it
// did not start (internal/coordinator), and the agent waits for a free one
// before it clones, in case a VM started since the coordinator last looked.
// A Linux guest is outside that limit: neither side counts it.
//
// A Linux guest cannot run this program, which is a macOS one: it gets
// Linux's runner archive, and the fork guard runs as the Linux guest program's
// guard (hyperv-guest.py, as in a Hyper-V or Apple container guest). Its
// resource reader (agent measure) is the one thing it lacks.
type tartProvider struct{}

// tartNetwork owns the agent's network and the descriptor passed to Tart.
// err is published by closing done. stop requests an orderly shutdown.
type tartNetwork struct {
	guest *os.File
	done  chan struct{}
	err   error
	stop  context.CancelFunc
}

func (n *tartNetwork) close() {
	n.stop()
	n.guest.Close()
	<-n.done
}

// MacOSVMLimit is the Virtualization framework's limit on macOS virtual
// machines running at once on one Mac.
const MacOSVMLimit = 2

// CloneName names a tart place's clone.
func CloneName(place string) string { return "runner-up-" + place }

// The folder of the Mac the clone sees, by the name tart mounts it under in
// the guest.
const (
	tartShareName  = "runner-up"
	tartGuestShare = "/Volumes/My Shared Files/" + tartShareName
	// A Linux guest mounts every share under one virtiofs mount, where the
	// image does not already.
	tartLinuxMount      = "/mnt/shared"
	tartLinuxGuestShare = tartLinuxMount + "/" + tartShareName
)

// tartGuestIsLinux says whether a's clone runs Linux.
func tartGuestIsLinux(a *AgentRun) bool { return a.Guest == config.GuestLinux }

// tartLinuxGuard is the Linux clone's fork guard hook, beside guest.py.
const tartLinuxGuard = "#!/bin/bash\nexec /usr/bin/python3 \"$(dirname \"$0\")/guest.py\" guard\n"

// tartScript runs in the clone as its guest agent's user. It leaves the
// registration on stdin for the resource reader and copies the runner and
// this program out of the shared folder, which macOS mounts once the clone's
// user has signed in. It starts the runner under the resource reader, with
// l's variables and, unless forks are allowed, the fork guard as its
// job-started hook. The runner runs that hook's path unquoted, so it lives
// in the home folder, not under the share's spaces. Its arguments are the
// share and the tool cache.
func tartScript(l runnerLaunch) string {
	return `set -eu
share=$1
if [ -n "${2:-}" ]; then export RUNNER_TOOL_CACHE="$2"; fi
i=0
until [ -r "$share/runner.tar.gz" ]; do
  i=$((i+1)); [ "$i" -le 120 ] || { echo "the shared folder never appeared in the clone" >&2; exit 1; }
  sleep 1
done
rm -rf "$HOME/actions-runner" ` + shellWord(tartGuest) + `
mkdir -p "$HOME/actions-runner" ` + shellWord(tartGuest) + `
tar xzf "$share/runner.tar.gz" -C "$HOME/actions-runner"
cp "$share/runner-up" ` + shellWord(tartGuest+"/runner-up") + `
chmod 0755 ` + shellWord(tartGuest+"/runner-up") + `
` + shellLaunch(l) + `cd "$HOME/actions-runner"
exec ` + shellWord(tartGuest+"/runner-up") + ` agent measure -- ./run.sh
`
}

// tartLinuxScript is tartScript for a Linux clone, run by bash as the guest
// agent's user, which may use sudo without a password, as on the Cirrus Labs
// images. It mounts the share if the image has not, waits for it, and unpacks
// the Linux runner and the guest program, which holds the fork guard. Then it
// starts the runner in a unit of its own, not in the guest agent's (see
// tartLinuxUnit). Standard input holds the registration; systemd-run hands it
// to the unit's process as its input, and that process reads it last, just
// before the runner starts, so no earlier command sees it. The script's
// arguments are the share and the tool cache.
func tartLinuxScript(l runnerLaunch) string {
	l.Env = append(l.Env, tartLinuxOOMHookVar+"="+tartGuest+"/oom-report.sh")
	var setenv strings.Builder
	for _, kv := range l.Env {
		name, _, _ := strings.Cut(kv, "=")
		setenv.WriteString(` --setenv=` + name + `="$` + name + `"`)
	}
	return `set -eu
share=$1
if [ -n "${2:-}" ]; then export RUNNER_TOOL_CACHE="$2"; fi
mnt=$(dirname "$share")
as_root() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo -n "$@"; fi; }
i=0
until [ -r "$share/runner.tar.gz" ]; do
  if ! mountpoint -q "$mnt"; then
    as_root mkdir -p "$mnt"
    as_root mount -t virtiofs com.apple.virtio-fs.automount "$mnt" || true
  fi
  i=$((i+1)); [ "$i" -le 120 ] || { echo "the shared folder never appeared in the clone" >&2; exit 1; }
  sleep 1
done
rm -rf "$HOME/actions-runner" ` + shellWord(tartGuest) + `
mkdir -p "$HOME/actions-runner" ` + shellWord(tartGuest) + `
tar xzf "$share/runner.tar.gz" -C "$HOME/actions-runner"
cp "$share/guest.py" ` + shellWord(tartGuest+"/guest.py") + `
printf '%s' ` + quote.ShQuote(tartLinuxOOMReport) + ` > ` + shellWord(tartGuest+"/oom-report.sh") + `
chmod 0755 ` + shellWord(tartGuest+"/oom-report.sh") + `
` + shellLaunch(l) + `icu=
/sbin/ldconfig -p 2>/dev/null | grep -q libicuuc || icu=--setenv=DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1
if [ "$(id -u)" = 0 ]; then set --; else set -- sudo -n; fi
exec "$@" systemd-run --quiet --pipe --wait --collect --unit=runner-up-job \
  --property=User="$(id -un)" --property=OOMPolicy=continue --property=MemoryAccounting=yes \
  --setenv=PATH="$PATH"` + setenv.String() + ` ${RUNNER_TOOL_CACHE:+--setenv=RUNNER_TOOL_CACHE="$RUNNER_TOOL_CACHE"} $icu \
  /bin/bash -c ` + quote.ShQuote(tartLinuxUnit) + ` runner-up
`
}

// tartLinuxUnit is what the runner's transient unit runs in a Linux clone. It
// reads the registration from its input, last, and starts the runner with it
// in registrationVar. It holds no "$": systemd expands variables in a unit's
// command line, and the unit's user has the runner's home folder as "~".
//
// The unit exists so that the kernel's out-of-memory killer, which kills the
// largest process of a job, ends that process and nothing else. In the guest
// agent's own unit, systemd's default policy (OOMPolicy=stop) stopped the
// whole unit once the kernel killed any process in it: the guest agent, the
// runner and every job process went, tart exec lost its connection, and
// GitHub saw a lost runner ten minutes later. In the runner's unit,
// OOMPolicy=continue lets the runner report the failed step. Neither the unit's
// settings nor its command line hold the registration.
const tartLinuxUnit = "read -r " + registrationVar + " && export " + registrationVar + " && cd ~/actions-runner && exec ./run.sh"

// tartLinuxOOMHookVar is the runner's job-completed hook.
const tartLinuxOOMHookVar = "ACTIONS_RUNNER_HOOK_JOB_COMPLETED"

// tartLinuxOOMReport is that hook. It runs in the runner's unit, so its
// cgroup's memory.events holds the kernel's own count of processes the
// out-of-memory killer ended there during the job: a clone runs one job. A
// process that died of any other SIGKILL, or a step that failed or was
// cancelled, is not counted, and the hook says nothing about it. The hook ends
// well in every case, so it never fails a job.
const tartLinuxOOMReport = `#!/bin/bash
cg=$(sed -n 's/^0:://p' /proc/self/cgroup)
n=$(sed -n 's/^oom_kill //p' "/sys/fs/cgroup${cg}/memory.events" 2>/dev/null)
if [ "${n:-0}" -gt 0 ] 2>/dev/null; then
  mem=$(awk '/^MemTotal:/{printf "%d", $2/1024}' /proc/meminfo)
  if [ "$n" = 1 ]; then what="1 process"; else what="$n processes"; fi
  echo "::warning title=Out of memory::The guest kernel's out-of-memory killer killed $what of this job (the runner's cgroup counts oom_kill=$n). The guest has ${mem} MiB of memory and no swap. A step that ended with exit code 137 was probably killed this way; give the place more memory (memoryMB in the setup file)."
fi
exit 0
`

func (tartProvider) shareDir(a *AgentRun) string { return filepath.Join(a.Dir(), "share") }

func (p tartProvider) clean(ctx context.Context, a *AgentRun) error {
	vm := CloneName(a.Place)
	vms, err := tartVMs(ctx)
	if err != nil {
		return err
	}
	for _, v := range vms {
		if v.Name != vm || v.Source != "local" {
			continue
		}
		if v.Running {
			tart(ctx, "stop", "--timeout", "10", vm)
		}
		if out, err := tart(ctx, "delete", vm); err != nil {
			return fmt.Errorf("tart delete %s: %s", vm, FirstLine(string(out), err))
		}
	}
	return os.RemoveAll(p.shareDir(a))
}

func (p tartProvider) run(ctx context.Context, a *AgentRun, jit string, out io.Writer) error {
	return p.runJob(ctx, a, jit, out, startTartNetwork)
}

func (p tartProvider) runJob(ctx context.Context, a *AgentRun, jit string, out io.Writer, startNetwork func(context.Context) (*tartNetwork, error)) (runErr error) {
	if msg := tartReady(); msg != "ok" {
		return errors.New(msg)
	}
	linux := tartGuestIsLinux(a)
	platform := runnerPlatform()
	if linux {
		platform = "linux-" + runnerArch()
	}
	tarball, err := runnerTarballFor(ctx, filepath.Join(a.StateDir, "cache"), platform)
	if err != nil {
		return err
	}
	share, err := ensureDir(p.shareDir(a))
	if err != nil {
		return err
	}
	if err := linkOrCopy(tarball, filepath.Join(share, "runner.tar.gz")); err != nil {
		return err
	}
	if linux {
		guest, err := linuxGuest(runnerArch(), p.launch(a))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(share, "guest.py"), []byte(guest), 0o644); err != nil {
			return err
		}
	} else if err := linkOrCopy(a.Self, filepath.Join(share, "runner-up")); err != nil {
		// The guest uses this program for readings even when the fork guard is off.
		return err
	}
	vm := CloneName(a.Place)
	if !linux {
		if err := waitForVMSlot(ctx, vm, a.BootTimeout, out); err != nil {
			return err
		}
	}
	if b, err := tart(ctx, "clone", a.Image, vm); err != nil {
		return fmt.Errorf("tart clone %s: %s", a.Image, FirstLine(string(b), err))
	}
	set := []string{"set", vm, "--cpu", strconv.Itoa(a.Cores), "--memory", strconv.Itoa(a.MemoryMB)}
	if a.DiskGB > 0 {
		set = append(set, "--disk-size", strconv.Itoa(a.DiskGB))
	}
	if b, err := tart(ctx, set...); err != nil {
		return fmt.Errorf("tart set: %s", FirstLine(string(b), err))
	}

	args := []string{"run", "--no-graphics", "--dir=" + tartShareName + ":" + share + ":ro"}
	var boot *exec.Cmd
	var vmDone chan struct{}
	// Tear down the network before stopping Tart. Closing Tart's end of
	// the link during an orderly stop otherwise looks like a link failure.
	defer func() {
		if vmDone == nil {
			return
		}
		boot.Process.Signal(syscall.SIGTERM)
		select {
		case <-vmDone:
		case <-time.After(30 * time.Second):
			boot.Process.Kill()
			<-vmDone
		}
	}()
	var network *tartNetwork
	if a.TartNetwork != "" {
		network, err = startNetwork(ctx)
		if err != nil {
			return fmt.Errorf("start isolated Tart network: %w", err)
		}
		defer func() {
			network.close()
			if network.err != nil {
				runErr = fmt.Errorf("isolated Tart network exited: %w", network.err)
			}
		}()
		// A failed frame link or local service must stop the job, including
		// a boot in progress. Neither startup nor teardown retries with NAT.
		netCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-network.done:
				cancel()
			case <-netCtx.Done():
			}
		}()
		ctx = netCtx
		args = append(args, "--net-fd=3")
	}
	boot = exec.Command("tart", append(args, vm)...)
	if network != nil {
		boot.ExtraFiles = []*os.File{network.guest}
	}
	boot.Stdout, boot.Stderr = out, out
	boot.WaitDelay = 5 * time.Second
	if err := boot.Start(); err != nil {
		return fmt.Errorf("tart run: %w", err)
	}
	if network != nil {
		network.guest.Close()
	}
	vmDone = make(chan struct{})
	go func() { boot.Wait(); close(vmDone) }()
	if err := waitForGuest(ctx, vm, a.BootTimeout, vmDone); err != nil {
		return err
	}
	fmt.Fprintf(out, "runner-up agent: clone %s of %s is up\n", vm, a.Image)

	// A kernel panic restarts the clone's system and ends the runner with it,
	// but its tart exec can go on waiting. So the job ends once the clone
	// reads a new boot session, or the clone stops.
	jobCtx, endJob := context.WithCancel(ctx)
	defer endJob()
	restarted := make(chan struct{})
	go func() {
		if WatchBootSession(jobCtx, func(c context.Context) string { return bootSession(c, vm, linux) }, a.GuestCheck) {
			close(restarted)
			endJob()
		}
	}()
	go func() {
		select {
		case <-vmDone:
			endJob()
		case <-jobCtx.Done():
		}
	}()
	script, guestShare := tartScript(p.launch(a)), tartGuestShare
	if linux {
		script, guestShare = tartLinuxScript(p.launch(a)), tartLinuxGuestShare
	}
	cmd := exec.Command("tart", "exec", "-i", vm, "/bin/bash", "-c", script, "runner-up", guestShare, a.ToolCache)
	cmd.Stdin = strings.NewReader(jit + "\n")
	lost := &tartLostWatch{}
	cmd.Stdout, cmd.Stderr = out, io.MultiWriter(out, lost)
	// Once tart exec has ended, its output is not waited for.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tart exec: %w", err)
	}
	execErr := waitOrStop(jobCtx, cmd, func() { cmd.Process.Signal(syscall.SIGTERM) }, 30*time.Second)
	select {
	case <-restarted:
		return fmt.Errorf("the clone's %s restarted during the job", map[bool]string{true: "Linux", false: "macOS"}[linux])
	default:
	}
	select {
	case <-vmDone:
		if ctx.Err() == nil {
			return fmt.Errorf("the clone stopped while the runner ran")
		}
	default:
	}
	// tart exec also ends when its connection to the guest agent drops, with
	// its own error and a failure status, though the runner may still run.
	// That is no end of the job: it fails the place, as a stopped clone does.
	if execErr != nil && jobCtx.Err() == nil && lost.seen() {
		return fmt.Errorf("tart exec lost its connection to the clone while the runner ran: %v", execErr)
	}
	return nil
}

// tartLostWatch reads tart exec's standard error for the error tart prints
// when its connection to the guest agent drops (a gRPC unavailable, code 14,
// such as "Transport became inactive"). A guest process's own failure status
// is no such sign: tart passes that on without this error.
type tartLostWatch struct {
	mu   sync.Mutex
	tail string
	hit  bool
}

func (w *tartLostWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tail += string(p)
	if strings.Contains(w.tail, "Error: unavailable (14)") {
		w.hit = true
	}
	if n := len(w.tail); n > 256 {
		w.tail = w.tail[n-256:]
	}
	return len(p), nil
}

func (w *tartLostWatch) seen() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hit
}

// tart runs tart with args, bounded by two minutes, and returns its output.
func tart(ctx context.Context, args ...string) ([]byte, error) {
	c, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return exec.CommandContext(c, "tart", args...).CombinedOutput()
}

// tartReady says "ok" when this machine can run tart places, or why not.
func tartReady() string {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return "tart places run only on Macs with Apple silicon"
	}
	if _, err := exec.LookPath("tart"); err != nil {
		return "tart is not installed (brew install cirruslabs/cli/tart)"
	}
	return "ok"
}

type tartVM struct {
	Name    string
	Source  string
	Running bool
}

func tartVMs(ctx context.Context) ([]tartVM, error) {
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, "tart", "list", "--format", "json")
	cmd.Stderr = io.Discard
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tart list: %w", err)
	}
	var vms []tartVM
	if err := json.Unmarshal(b, &vms); err != nil {
		return nil, fmt.Errorf("tart list: %w", err)
	}
	return vms, nil
}

// runningMacVMs names the macOS virtual machines tart runs on this Mac: only
// those count toward the framework's limit. A running VM whose system cannot
// be read counts, since it may be one.
func runningMacVMs(ctx context.Context) ([]string, error) {
	vms, err := tartVMs(ctx)
	if err != nil {
		return nil, err
	}
	running := []string{}
	for _, vm := range vms {
		if vm.Source != "local" || !vm.Running {
			continue
		}
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		b, err := exec.CommandContext(c, "tart", "get", vm.Name, "--format", "json").Output()
		cancel()
		var got struct{ OS string }
		if err == nil && json.Unmarshal(b, &got) == nil && got.OS != "" && got.OS != "darwin" {
			continue
		}
		running = append(running, vm.Name)
	}
	return running, nil
}

// waitForVMSlot waits, up to timeout, until fewer than macOSVMLimit macOS
// VMs other than vm run on this Mac.
func waitForVMSlot(ctx context.Context, vm string, timeout time.Duration, out io.Writer) error {
	deadline := time.Now().Add(timeout)
	said := false
	for {
		vms, err := runningMacVMs(ctx)
		if err != nil {
			return err
		}
		var others []string
		for _, v := range vms {
			if v != vm {
				others = append(others, v)
			}
		}
		if len(others) < MacOSVMLimit {
			return nil
		}
		if !said {
			fmt.Fprintf(out, "runner-up agent: waiting for a macOS VM to stop: macOS runs at most %d at once, and %s run\n",
				MacOSVMLimit, strings.Join(others, ", "))
			said = true
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("macOS already ran %d VMs (%s) for %s", len(others), strings.Join(others, ", "), timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// waitForGuest waits until the clone's guest agent answers, up to timeout.
func waitForGuest(ctx context.Context, vm string, timeout time.Duration, vmDone <-chan struct{}) error {
	deadline := time.Now().Add(timeout)
	for {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := exec.CommandContext(c, "tart", "exec", vm, "/usr/bin/true").Run()
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the clone did not come up within %s", timeout)
		}
		select {
		case <-vmDone:
			return fmt.Errorf("the clone stopped while booting")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// bootSessionUUID is how macOS prints kern.bootsessionuuid: a UUID the kernel
// makes afresh at each boot. kern.boottime would not do: macOS moves it
// whenever the clock is set, as a new clone's clock is soon after boot.
var bootSessionUUID = regexp.MustCompile(`^(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// bootSession reads the clone's boot session, or "" when it cannot. A Linux
// kernel makes a new UUID at each boot too: its boot_id.
func bootSession(ctx context.Context, vm string, linux bool) string {
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	read := []string{"/usr/sbin/sysctl", "-n", "kern.bootsessionuuid"}
	if linux {
		read = []string{"/bin/cat", "/proc/sys/kernel/random/boot_id"}
	}
	b, err := exec.CommandContext(c, "tart", append([]string{"exec", vm}, read...)...).Output()
	if now := strings.TrimSpace(string(b)); err == nil && bootSessionUUID.MatchString(now) {
		return now
	}
	return ""
}

// WatchBootSession reads the clone's boot session every interval until ctx
// ends, and reports true once a reading differs from the first: the clone's
// macOS restarted, and its runner went with it. A reading that fails, or is
// no UUID, counts for nothing, so a clone too busy to answer is never taken
// for a restarted one.
func WatchBootSession(ctx context.Context, read func(context.Context) string, interval time.Duration) bool {
	first := ""
	for {
		if now := read(ctx); bootSessionUUID.MatchString(now) {
			if first == "" {
				first = now
			} else if now != first {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

// linkOrCopy puts src at dst, as a hard link where it can.
func linkOrCopy(src, dst string) error {
	os.Remove(dst)
	if os.Link(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
