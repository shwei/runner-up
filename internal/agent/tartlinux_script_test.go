//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent: the Linux script is the whole guest side of the provider, so it runs
// here as bash would in the guest, with the share already mounted: it unpacks
// the Linux runner and the guest program into the user's home folder, reads
// the registration last, from its input, and starts the runner with it and no
// other copy of it anywhere.
func TestTartLinuxScriptStartsTheRunnerWithTheRegistrationFromItsInput(t *testing.T) {
	dir := t.TempDir()
	home, share := filepath.Join(dir, "home"), filepath.Join(dir, "mnt", "shared", "runner-up")
	os.MkdirAll(home, 0o700)
	os.MkdirAll(share, 0o700)
	if err := writeTarGz(filepath.Join(share, "runner.tar.gz"), "run.sh", fakeRunSH); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(share, "guest.py"), []byte("# guest\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "done"), nil, 0o600)
	a := &AgentRun{Place: "linux-1", Guest: "linux", Cores: 4, MemoryMB: 6144}
	script := tartLinuxScript(tartProvider{}.launch(a))
	jit := "jit-for-the-linux-script"
	tools := filepath.Join(dir, "toolcache")
	cmd := testrun.Command(t, "/bin/bash", "-c", script, "runner-up", share, tools)
	cmd.Env = append(os.Environ(), "HOME="+home, "MAC_DIR="+dir)
	cmd.Stdin = strings.NewReader(jit + "\n")
	runScript(t, cmd, dir)
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(b))
	}
	if got := read("registrations"); got != jit {
		t.Errorf("the runner got registration %q", got)
	}
	hook := filepath.Join(home, ".runner-up", "fork-guard.sh")
	if got := read("hooks"); got != hook {
		t.Errorf("the runner's hook is %q, want %q", got, hook)
	}
	if got := read("toolcaches"); got != tools {
		t.Errorf("the runner's tool cache is %q", got)
	}
	if b, _ := os.ReadFile(hook); string(b) != tartLinuxGuard {
		t.Errorf("the hook holds %q", b)
	}
	if _, err := os.Stat(filepath.Join(home, ".runner-up", "guest.py")); err != nil {
		t.Errorf("the guest program was not copied beside the hook: %v", err)
	}
	// No file the script wrote holds the registration.
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && filepath.Base(path) != "registrations" {
			if b, _ := os.ReadFile(path); strings.Contains(string(b), jit) {
				t.Errorf("%s holds the registration", path)
			}
		}
		return nil
	})
}

// Intent: an image that does not mount tart's share on its own is still
// served: the script mounts tart's virtiofs tag under the share's parent as
// root (through sudo without a password, as the Cirrus Labs images allow), then
// goes on.
func TestTartLinuxScriptMountsTheShareWhenTheImageDoesNot(t *testing.T) {
	dir := t.TempDir()
	home, stage, bin := filepath.Join(dir, "home"), filepath.Join(dir, "stage"), filepath.Join(dir, "bin")
	mnt := filepath.Join(dir, "mnt", "shared")
	for _, d := range []string{home, stage, bin} {
		os.MkdirAll(d, 0o700)
	}
	if err := writeTarGz(filepath.Join(stage, "runner.tar.gz"), "run.sh", fakeRunSH); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(stage, "guest.py"), []byte("# guest\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "go"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "done"), nil, 0o600)
	// The stand-ins: mountpoint says no until mount ran; sudo records that it
	// ran its command; mount puts the staged share where tart's would be.
	for name, body := range map[string]string{
		"mountpoint": "#!/bin/sh\n[ -e \"$MAC_DIR/mounted\" ]\n",
		"sudo":       "#!/bin/sh\necho \"sudo $*\" >> \"$MAC_DIR/calls\"\n[ \"$1\" = -n ] || exit 9\nshift\nexec \"$@\"\n",
		"mount": "#!/bin/sh\necho \"mount $*\" >> \"$MAC_DIR/calls\"\n[ \"$1 $2 $3\" = \"-t virtiofs com.apple.virtio-fs.automount\" ] || exit 9\n" +
			"mkdir -p \"$4/runner-up\" && cp \"$MAC_DIR/stage/\"* \"$4/runner-up/\" && touch \"$MAC_DIR/mounted\"\n",
	} {
		os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755)
	}
	a := &AgentRun{Place: "linux-1", Guest: "linux"}
	cmd := testrun.Command(t, "/bin/bash", "-c", tartLinuxScript(tartProvider{}.launch(a)), "runner-up", filepath.Join(mnt, "runner-up"), "")
	cmd.Env = append(os.Environ(), "HOME="+home, "MAC_DIR="+dir, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Stdin = strings.NewReader("jit-mounted\n")
	runScript(t, cmd, dir)
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if got, want := strings.TrimSpace(string(b)), "sudo -n mkdir -p "+mnt+"\nsudo -n mount -t virtiofs com.apple.virtio-fs.automount "+mnt; !strings.Contains(string(b), "mount -t virtiofs com.apple.virtio-fs.automount "+mnt) {
		t.Errorf("the script ran %q, want %q", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "registrations")); strings.TrimSpace(string(b)) != "jit-mounted" {
		t.Errorf("the runner got registration %q", b)
	}
}

// runScript runs the stand-in runner's script to its end. The stand-in job
// leaves a process running, as a real job does, so output goes to a file, and
// the job's process is ended after.
func runScript(t *testing.T, cmd *exec.Cmd, dir string) {
	t.Helper()
	log, err := os.Create(filepath.Join(dir, "script.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	t.Cleanup(func() {
		b, _ := os.ReadFile(filepath.Join(dir, "job.pid"))
		if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 1 {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if err := cmd.Run(); err != nil {
		b, _ := os.ReadFile(filepath.Join(dir, "script.log"))
		t.Fatalf("the script failed: %v\n%s", err, b)
	}
}
