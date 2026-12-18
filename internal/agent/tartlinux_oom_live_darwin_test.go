package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/runner-up/internal/config"
	"github.com/kunchenguid/runner-up/internal/testrun"
)

// Intent (README, "tart places", Linux guests): a job that runs the Linux
// guest out of memory fails its own step and leaves the runner alive. The
// kernel's out-of-memory killer ends the job's process; the guest's agent, the
// runner and the job's other processes go on, so the runner reports the failed
// step to GitHub and the place is cleaned up as after any job. A failed step
// that the kernel did not kill for memory gets no such reason.
//
// Before the fix the runner ran in the guest agent's own systemd unit, whose
// default policy stops the whole unit once the kernel kills any process in it:
// the agent, the runner and the job all went, tart exec lost its connection,
// and GitHub saw a lost runner ten minutes later.
//
// The stand-in runner does what the real one does around a job: it reads its
// registration from the environment and removes it, runs two job processes as
// children (one that allocates until the guest has no memory left, one that
// kills itself with SIGKILL), says how each ended, runs the job-completed hook,
// and exits normally. The guest is small (2 GiB), so the test needs no host
// memory beyond it. Run it with make test-real-tart, a disposable store, and
// RUNNER_UP_TART_TEST_IMAGE naming a Linux image (read-only: each run clones
// it).
const oomStandInRunner = `#!/bin/bash
echo "stand-in runner started in $(cut -d: -f3 /proc/self/cgroup)"
[ -n "${ACTIONS_RUNNER_INPUT_JITCONFIG:-}" ] || { echo "no registration"; exit 2; }
unset ACTIONS_RUNNER_INPUT_JITCONFIG
/usr/bin/python3 - <<'PY'
b = []
while True:
    b.append(b"x" * (32 << 20))
PY
echo "stand-in job 1 (memory hog) ended with status $?"
bash -c 'kill -KILL $$'
echo "stand-in job 2 (plain SIGKILL) ended with status $?"
"$ACTIONS_RUNNER_HOOK_JOB_COMPLETED"
echo "stand-in runner survived and reported the job"
`

func TestRealTartLinuxJobOutOfMemoryLeavesTheRunnerAlive(t *testing.T) {
	image := realTartNetworkFixture(t)
	dir, err := os.MkdirTemp("", "ru-tart-oom-") // Darwin's Unix socket path is limited to 104 bytes.
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, "runner.tar.gz")
	if err := writeTarGz(archive, "run.sh", oomStandInRunner); err != nil {
		t.Fatal(err)
	}
	oldArchive := runnerArchive
	runnerArchive = archive
	defer func() { runnerArchive = oldArchive }()
	place := &AgentRun{Provider: config.ProviderTart, Place: filepath.Base(dir), Image: image, Guest: config.GuestLinux, TartNetwork: "isolated",
		Cores: 2, MemoryMB: 2048, StateDir: filepath.Join(dir, "state"), BootTimeout: 120 * time.Second, GuestCheck: 2 * time.Second}
	log, err := os.Create(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	jit := "disposable-not-a-registration"
	// The agent takes the registration, then holds its input open: a closed
	// input is a lost link.
	in, commands := io.Pipe()
	defer in.Close()
	defer commands.Close()
	result := make(chan int, 1)
	go func() {
		result <- agentRunPlace(place, tartProvider{}, io.MultiReader(strings.NewReader(jit+"\n"), in), log)
	}()
	// The agent's output is kept whatever happens, so a hang shows its cause.
	defer func() {
		b, _ := os.ReadFile(log.Name())
		t.Logf("agent output:\n%s", b)
	}()
	code := testrun.Receive(t, result, "the agent's run of the place")
	b, _ := os.ReadFile(log.Name())
	out := string(b)

	if code != ExitDone {
		t.Errorf("the agent exited %d, want %d: the job's out-of-memory kill took the runner with it", code, ExitDone)
	}
	for _, want := range []string{
		"stand-in job 1 (memory hog) ended with status 137",
		"stand-in job 2 (plain SIGKILL) ended with status 137",
		"stand-in runner survived and reported the job",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q", want)
		}
	}
	// The kernel's own count of kills for memory is the evidence: the hook
	// names it once, for the one process the kernel killed, not for the
	// process that killed itself.
	if got := strings.Count(out, "out-of-memory killer"); got != 1 {
		t.Errorf("the output names the out-of-memory killer %d times, want 1", got)
	}
	if !strings.Contains(out, "killed 1 process") {
		t.Errorf("the output does not count the one killed process")
	}
	if strings.Contains(out, jit) {
		t.Error("the agent's output holds the registration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	vms, err := tartVMs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, vm := range vms {
		if vm.Name == CloneName(place.Place) {
			t.Errorf("the clone outlived the job: %+v", vm)
		}
	}
}
