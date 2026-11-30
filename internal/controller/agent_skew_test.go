// SPDX-License-Identifier: Apache-2.0

//go:build agentskew

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// These tests run a kubeneuron-agent binary, possibly of another release,
// against this tree's controller routes and store. hack/agent-skew.sh builds
// the binaries and runs the tests in a Linux container, where the file
// SKEW_BOOT_FILE is bound over the kernel's boot ID. The test file is also
// built in the tree of an earlier release, so it uses only what both have.

// skewGPU is the GPU of the fake nvidia-smi of hack/agent-skew.
const skewGPU = "GPU-00000000-0000-4000-8000-00000000a5e0"

type skewAuth struct{}

func (skewAuth) AuthenticateAgent(*http.Request) (httpapi.AgentPrincipal, error) {
	return httpapi.AgentPrincipal{NodeName: "node-a", NodeUID: "node-uid-a"}, nil
}

func skewEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s is not set; run hack/agent-skew.sh", name)
	}
	return v
}

// setSkewBoot makes id the node's boot ID.
func setSkewBoot(t *testing.T, id string) {
	t.Helper()
	if err := os.WriteFile(skewEnv(t, "SKEW_BOOT_FILE"), []byte(id+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(got)) != id {
		t.Fatalf("the kernel's boot ID reads %q (%v), want %q: is SKEW_BOOT_FILE bound over it?", got, err, id)
	}
}

// skewController serves the agent routes of a controller of this tree.
func skewController(t *testing.T) (*Controller, *storesqlite.Store, string) {
	t.Helper()
	c, st := stackTestControllerWithActuator(t, wholeDeviceTopologyPlatform(), &hostActuator{})
	c.actuator = agentrpc.New(st, 0)
	srv := httptest.NewServer(httpapi.New(c).AgentRoutes(skewAuth{}))
	t.Cleanup(srv.Close)
	return c, st, srv.URL
}

type skewAgent struct {
	t      *testing.T
	bin    string
	url    string
	args   []string
	cmd    *exec.Cmd
	exited chan struct{}
}

// startSkewAgent runs the agent of SKEW_AGENT (or of the variable named by
// bin) on node-a. Its state, such as the action journal and the kernel log
// cursors, is in /var/lib/kube-neuron, as on a node.
func startSkewAgent(t *testing.T, bin, url string, extra ...string) *skewAgent {
	t.Helper()
	a := &skewAgent{t: t, bin: skewEnv(t, bin), url: url, args: extra}
	a.start()
	t.Cleanup(a.stop)
	return a
}

func (a *skewAgent) start() {
	a.t.Helper()
	args := append([]string{
		"--controller", a.url, "--allow-insecure-http", "--node", "node-a", "--token", "skew",
		"--nvidia-smi", skewEnv(a.t, "SKEW_SMI"), "--registration-interval", "1s",
	}, a.args...)
	a.cmd = exec.Command(a.bin, args...)
	logPath := filepath.Join(os.Getenv("SKEW_LOG_DIR"), strings.NewReplacer("/", "_", " ", "_").Replace(a.t.Name())+"."+filepath.Base(a.bin)+".log")
	if out, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		a.cmd.Stdout, a.cmd.Stderr = out, out
	}
	if err := a.cmd.Start(); err != nil {
		a.t.Fatal(err)
	}
	a.exited = make(chan struct{})
	go func(cmd *exec.Cmd, exited chan struct{}) {
		_ = cmd.Wait()
		close(exited)
	}(a.cmd, a.exited)
}

func (a *skewAgent) stop() {
	select {
	case <-a.exited:
		return
	default:
	}
	_ = a.cmd.Process.Signal(os.Interrupt)
	select {
	case <-a.exited:
	case <-time.After(10 * time.Second):
		_ = a.cmd.Process.Kill()
		<-a.exited
	}
}

func skewWait(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s", what, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func skewNode(t *testing.T, st *storesqlite.Store) *types.Node {
	t.Helper()
	n, err := st.GetNode(context.Background(), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// waitRegistered waits for the agent's registration on boot.
func waitRegistered(t *testing.T, st *storesqlite.Store, boot string) {
	t.Helper()
	skewWait(t, "registration on boot "+boot, 30*time.Second, func() bool {
		n := skewNode(t, st)
		return !n.AgentLastSeen.IsZero() && n.BootID == boot
	})
}

// The agent registers, keeps registering, reports its GPU, carries out an
// action and answers one it refuses. SKEW_WANT_REFUSAL is the refusal code
// that controller of this tree should read from the agent for a reboot on
// a node that is not armed.
func TestAgentSkewWire(t *testing.T) {
	setSkewBoot(t, "00000000-0000-4000-8000-0000000000b1")
	_, st, url := skewController(t)
	startSkewAgent(t, "SKEW_AGENT", url, "--enable-node-level-actions")

	waitRegistered(t, st, "00000000-0000-4000-8000-0000000000b1")
	first := skewNode(t, st).AgentLastSeen
	skewWait(t, "a second registration", 30*time.Second, func() bool { return skewNode(t, st).AgentLastSeen.After(first) })
	skewWait(t, "the GPU in the agent's report", 30*time.Second, func() bool {
		gpus := skewNode(t, st).GPUs
		return len(gpus) == 1 && gpus[0].UUID == skewGPU
	})

	a := agentrpc.New(st, 0)
	node := *skewNode(t, st)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := a.Execute(ctx, node, types.Action{ID: "skew-idle", IncidentID: "skew", Type: types.ActionIdleCheck,
		Params: map[string]string{"gpu_index": "0", "gpu_uuid": skewGPU}, Timeout: 20 * time.Second})
	if err != nil || res == nil || !res.OK {
		t.Fatalf("idle_check: %+v, %v", res, err)
	}

	res, err = a.Execute(ctx, node, types.Action{ID: "skew-reboot", IncidentID: "skew", Type: types.ActionReboot,
		Params: map[string]string{"boot_id": node.BootID}, Timeout: 20 * time.Second})
	if err == nil || res == nil || res.OK {
		t.Fatalf("reboot on a node that is not armed: %+v, %v", res, err)
	}
	if want := os.Getenv("SKEW_WANT_REFUSAL"); res.Refusal != want {
		t.Fatalf("refusal = %q, want %q (error: %s)", res.Refusal, want, res.Error)
	}
	t.Logf("refused reboot: refusal=%q error=%q", res.Refusal, res.Error)
}
