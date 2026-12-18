//go:build darwin

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Intent (README, "tart places", Linux guests): a tart place set to a Linux
// guest clones a Linux image, mounts the agent's share over virtiofs under
// /mnt/shared, runs GitHub's Linux runner from it, reads the registration on
// its input and only there, and decides forks with the guest program's guard,
// since the Mac's own program cannot run in Linux. It is no macOS VM: the
// agent never waits for a free macOS VM, and the clone's boot session is its
// kernel's boot_id. The tests run the real agent over a stand-in tart whose
// guest is Linux.
//
// linuxFakeTart is isolatedFakeTart whose clones run Linux: they read their
// boot session from /proc/sys/kernel/random/boot_id (the sysctl is no Linux
// program) and see the share under /mnt/shared.
func linuxFakeTart() string {
	s := isolatedFakeTart()
	s = strings.Replace(s, `echo darwin > "$t/vms/$2/os"`, `echo linux > "$t/vms/$2/os"`, 1)
	s = strings.Replace(s, `  /usr/sbin/sysctl) cat "$v/boot";;`, `  /bin/cat) [ "$1 $2" = "/bin/cat /proc/sys/kernel/random/boot_id" ] && cat "$v/boot" | tr 'A-F' 'a-f';;`, 1)
	s = strings.Replace(s, `"/Volumes/My Shared Files/runner-up"`, `"/mnt/shared/runner-up"`, 1)
	return s
}

func newLinuxTartMac(t *testing.T) *mac {
	m := newTartMac(t)
	os.WriteFile(filepath.Join(m.dir, "bin", "tart"), []byte(linuxFakeTart()), 0o755)
	writeLinuxGuestTools(t, filepath.Join(m.dir, "bin"))
	return m
}

func TestTartPlaceLinuxGuestRunsTheJobOverTheIsolatedNetwork(t *testing.T) {
	m := newLinuxTartMac(t)
	// Two macOS VMs run outside runner-up, the framework's whole limit. A
	// Linux clone is no third one, so the agent clones at once.
	for _, name := range []string{"proof-1", "proof-2"} {
		os.MkdirAll(m.vm(name), 0o700)
		os.WriteFile(filepath.Join(m.vm(name), "os"), []byte("darwin\n"), 0o600)
		os.WriteFile(filepath.Join(m.vm(name), "running"), []byte("0\n"), 0o600)
	}
	jit := "eyJydW5uZXIiOiJydW5uZXItdXAtbGludXgtMSJ9-linux-1"
	a := m.run(jit, "--provider", "tart", "--place", "linux-1", "--image", "ghcr.io/cirruslabs/ubuntu:latest", "--guest", "linux",
		"--tart-network", "isolated", "--cores", "4", "--memory", "6144", "--boot-timeout", "30", "--guest-check", "1")
	vm := m.vm(CloneName("linux-1"))
	m.eventually("the runner starts in the clone", a, func() bool { return m.pid("runner.pid") > 0 })

	share := filepath.Join(m.state, "places", "linux-1", "share")
	log := m.lines(filepath.Join("tart", "tart.log"))
	// The isolated transport is mandatory: the one boot line names the
	// datagram descriptor, and tart is never run without it.
	wantRun := "run --no-graphics --dir=runner-up:" + share + ":ro --net-fd=3 " + CloneName("linux-1")
	if !contains(log, wantRun) || m.tartRuns("run ") != 1 {
		t.Errorf("tart ran %q, want only %q", log, wantRun)
	}
	if b, _ := os.ReadFile(filepath.Join(vm, "netfd")); strings.TrimSpace(string(b)) != "AF_UNIX SOCK_DGRAM" {
		t.Errorf("tart's --net-fd descriptor is %q, want an AF_UNIX SOCK_DGRAM socket", b)
	}
	if strings.Contains(a.output(), "waiting for a macOS VM") || m.tartRuns("get ") != 0 {
		t.Errorf("the agent counted macOS VMs for a Linux clone:\n%s", a.output())
	}
	// The clone sees the Linux runner and the guest program, not this
	// program: it is a macOS one.
	entries, _ := os.ReadDir(share)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "guest.py runner.tar.gz" {
		t.Errorf("the clone sees %v", names)
	}
	// It read the share by its Linux path and the boot session from its
	// kernel's boot_id, never by macOS's sysctl.
	if !strings.Contains(strings.Join(log, "\n"), "exec -i "+CloneName("linux-1")+" /bin/bash -c") {
		t.Errorf("the runner did not start through tart exec: %q", log)
	}
	m.eventually("the agent reads the clone's boot session twice", a, func() bool {
		return m.tartRuns("exec "+CloneName("linux-1")+" /bin/cat /proc/sys/kernel/random/boot_id") >= 2
	})
	if m.tartRuns("exec "+CloneName("linux-1")+" /usr/sbin/sysctl") != 0 {
		t.Error("the agent read a macOS boot session in a Linux clone")
	}
	if got := m.lines("registrations"); len(got) != 1 || got[0] != jit {
		t.Errorf("the runner got registrations %q", got)
	}
	for _, line := range log {
		if strings.Contains(line, jit) {
			t.Errorf("the registration appeared in a tart command line: %q", line)
		}
	}
	// The hook is the guest program's guard, and decides as the guard does.
	hook := filepath.Join(vm, "home", ".runner-up", "fork-guard.sh")
	if got := m.lines("hooks"); len(got) != 1 || got[0] != hook {
		t.Errorf("the runner's hook is %q, want %q", got, hook)
	}
	if guard(t, hook, "pull-request-521-fork.json") || !guard(t, hook, "pull-request-527-same-repo.json") {
		t.Error("the Linux clone's fork guard does not decide as the guard does")
	}

	m.touch("go")
	m.eventually("the job starts", a, func() bool { return strings.Contains(a.output(), "Running job: build") })
	m.touch("done")
	if code := m.exit(a); code != ExitDone {
		t.Fatalf("the agent exited %d:\n%s", code, a.output())
	}
	if exists(vm) || exists(share) {
		t.Errorf("the clone or its folder outlived the job: %v %v", exists(vm), exists(share))
	}
	if !strings.Contains(a.output(), "runner-up agent: place linux-1 finished") || strings.Contains(a.output(), "isolated Tart network") {
		t.Errorf("the agent said:\n%s", a.output())
	}
}

func TestTartPlaceEndsTheJobWhenTheLinuxClonesBootIDChanges(t *testing.T) {
	m := newLinuxTartMac(t)
	a := m.run("jit-linux-2", "--provider", "tart", "--place", "linux-2", "--image", "ghcr.io/cirruslabs/ubuntu:latest", "--guest", "linux",
		"--boot-timeout", "30", "--guest-check", "1")
	vm := m.vm(CloneName("linux-2"))
	m.eventually("the runner starts in the clone", a, func() bool { return m.pid("runner.pid") > 0 })
	m.touch("go")
	m.eventually("the job starts", a, func() bool { return strings.Contains(a.output(), "Running job: build") })
	m.eventually("the agent reads the clone's boot session twice", a, func() bool {
		return m.tartRuns("exec "+CloneName("linux-2")+" /bin/cat /proc/sys/kernel/random/boot_id") >= 2
	})
	if err := os.WriteFile(filepath.Join(vm, "boot"), []byte("0f9a2b4c-7d1e-4c2a-8b5f-3e6d7a8b9c0d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := m.exit(a); code != ExitFailed {
		t.Fatalf("the agent exited %d, want %d:\n%s", code, ExitFailed, a.output())
	}
	if !strings.Contains(a.output(), "the clone's Linux restarted during the job") {
		t.Errorf("the agent said:\n%s", a.output())
	}
	if exists(vm) {
		t.Error("the restarted clone was not deleted")
	}
}

// lossyFakeTart is linuxFakeTart whose `tart exec` of the runner script ends,
// as Tart's does when its connection to the guest agent drops, once the test
// makes the file lose: the guest process is left as it was, and tart prints its
// own error on standard error and exits 1.
func lossyFakeTart() string {
	return strings.Replace(linuxFakeTart(), `    HOME=$v/home exec "${args[@]}";;`, `    HOME=$v/home "${args[@]}" <&0 &
    p=$!
    while kill -0 $p 2>/dev/null; do
      if [ -e "$MAC_DIR/lose" ]; then
        echo "Error: unavailable (14): Transport became inactive" >&2
        exit 1
      fi
      sleep 0.05
    done
    wait $p;;`, 1)
}

// Intent (a bug the first real Firstmate lint job on a Linux guest found: the
// job's tart exec dropped with "Transport became inactive" 106 s into the
// lint step, the agent called it a normal end, exit 0, and deleted the clone,
// so GitHub only noticed ten minutes later that the runner was lost). A
// tart exec that ends because its connection to the guest dropped, while the
// runner ran and nothing asked it to stop, fails the place and deletes the
// clone; a runner that ended on its own, or by a stop, is still a normal end.
func TestTartPlaceFailsWhenTheExecConnectionToTheGuestIsLost(t *testing.T) {
	m := newTartMac(t)
	os.WriteFile(filepath.Join(m.dir, "bin", "tart"), []byte(lossyFakeTart()), 0o755)
	writeLinuxGuestTools(t, filepath.Join(m.dir, "bin"))
	a := m.run("jit-lost", "--provider", "tart", "--place", "linux-lost", "--image", "ghcr.io/cirruslabs/ubuntu:latest", "--guest", "linux",
		"--tart-network", "isolated", "--boot-timeout", "30", "--guest-check", "1")
	vm := m.vm(CloneName("linux-lost"))
	m.eventually("the runner starts in the clone", a, func() bool { return m.pid("runner.pid") > 0 })
	m.touch("go")
	m.eventually("the job starts", a, func() bool { return strings.Contains(a.output(), "Running job: build") })
	m.touch("lose")
	if code := m.exit(a); code != ExitFailed {
		t.Fatalf("the agent exited %d, want %d:\n%s", code, ExitFailed, a.output())
	}
	if !strings.Contains(a.output(), "lost its connection to the clone") || strings.Contains(a.output(), "place linux-lost finished") {
		t.Errorf("the agent said:\n%s", a.output())
	}
	if exists(vm) {
		t.Error("the clone was not deleted")
	}
}
