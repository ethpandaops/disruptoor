package api

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/disruptoor/internal/backend/conntrack"
	"github.com/ethpandaops/disruptoor/internal/backend/iptables"
	"github.com/ethpandaops/disruptoor/internal/backend/tc"
	"github.com/ethpandaops/disruptoor/internal/discovery"
	"github.com/ethpandaops/disruptoor/internal/state"
)

// A client that hangs up must not leave partitions or shaping that GET no
// longer reports and that no later PUT or clear removes.

func TestCanceledPutDoesNotOrphanPartition(t *testing.T) {
	k, svc := newKernelService(t)
	part := `{"partitions":[{"name":"split","groups":[{"id":"alpha"},{"id":"bravo"}]}]}`
	requireStatus(t, svc, http.MethodPut, "/v1/state", part, http.StatusOK)
	require.Positive(t, k.drops(11), "partition not installed")

	serve(canceledContext(), svc, http.MethodPut, "/v1/state", `{}`) // the client gave up
	requireStatus(t, svc, http.MethodPut, "/v1/state", `{}`, http.StatusOK)
	requireStatus(t, svc, http.MethodPost, "/v1/state/clear", ``, http.StatusOK)

	require.Zero(t, k.drops(11), "alpha still drops traffic to bravo while GET reports %+v", svc.GetState())
}

func TestCanceledPutDoesNotOrphanShaping(t *testing.T) {
	k, svc := newKernelService(t)
	shape := `{"shaping":[{"name":"slow","target":{"id":"alpha"},"scope":["include_control"],"delay":"200ms"}]}`
	requireStatus(t, svc, http.MethodPut, "/v1/state", shape, http.StatusOK)

	serve(canceledContext(), svc, http.MethodPut, "/v1/state", `{}`) // the client gave up
	requireStatus(t, svc, http.MethodPost, "/v1/state/clear", ``, http.StatusOK)

	require.Empty(t, k.qdisc(11), "alpha is still shaped while GET reports %+v", svc.GetState())
}

// fakeKernel models iptables chains and the root qdisc in each pid's netns,
// with the exit codes of the real commands, and fails every command whose
// context is done, as exec.CommandContext does.
type fakeKernel struct {
	mu     sync.Mutex
	chains map[int]map[string][][]string
	qdiscs map[int]string
}

func exitError(code int) error {
	return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
}

func (k *fakeKernel) Run(ctx context.Context, pid int, name string, args ...string) ([]byte, []byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if k.chains[pid] == nil {
		k.chains[pid] = map[string][][]string{"INPUT": nil, "OUTPUT": nil}
	}
	ch := k.chains[pid]
	switch {
	case name == "iptables" && args[0] == "-N":
		if _, ok := ch[args[1]]; ok {
			return nil, nil, exitError(1)
		}
		ch[args[1]] = nil
	case name == "iptables" && args[0] == "-F":
		if _, ok := ch[args[1]]; !ok {
			return nil, nil, exitError(1)
		}
		ch[args[1]] = nil
	case name == "iptables" && args[0] == "-C":
		for _, r := range ch[args[1]] {
			if strings.Join(r, " ") == strings.Join(args[2:], " ") {
				return nil, nil, nil
			}
		}
		return nil, nil, exitError(1)
	case name == "iptables" && args[0] == "-A":
		ch[args[1]] = append(ch[args[1]], args[2:])
	case name == "tc" && args[1] == "add":
		k.qdiscs[pid] = strings.Join(args, " ")
	case name == "tc" && args[1] == "del":
		if k.qdiscs[pid] == "" {
			return nil, nil, exitError(2)
		}
		delete(k.qdiscs, pid)
	}
	return nil, nil, nil
}

// drops counts the DROP rules reachable from OUTPUT in pid's netns.
func (k *fakeKernel) drops(pid int) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, jump := range k.chains[pid]["OUTPUT"] {
		for _, r := range k.chains[pid][jump[len(jump)-1]] {
			if strings.Contains(strings.Join(r, " "), "-j DROP") {
				n++
			}
		}
	}
	return n
}

func (k *fakeKernel) qdisc(pid int) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.qdiscs[pid]
}

// newKernelService wires the real backends to a fakeKernel; alpha has pid
// 11 and bravo pid 12.
func newKernelService(t *testing.T) (*fakeKernel, *service) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	k := &fakeKernel{chains: map[int]map[string][][]string{}, qdiscs: map[int]string{}}
	beacon := func(name string, pid int, ip string) discovery.Container {
		return discovery.Container{
			ID: name, Name: name, PID: pid,
			Labels: map[string]string{"com.kurtosistech.custom.ethereum-package.client-type": "beacon"},
			IPs:    []net.IP{net.ParseIP(ip)},
			Ports:  []discovery.Port{{Name: "tcp-discovery", Number: 9000, Protocol: "TCP"}},
		}
	}
	disc := listDiscovery{beacon("alpha", 11, "10.0.0.1"), beacon("bravo", 12, "10.0.0.2")}
	svc, err := NewService(logger, Config{
		Addr: ":0", Discovery: disc,
		Iptables:  iptables.NewService(logger, k, nil),
		TC:        tc.NewService(logger, k, nil),
		Conntrack: conntrack.NewService(logger, k),
	})
	require.NoError(t, err)
	return k, svc.(*service)
}

// listDiscovery selects containers by name with the "id" key.
type listDiscovery []discovery.Container

func (listDiscovery) Start(context.Context) error { return nil }
func (listDiscovery) Stop() error                 { return nil }
func (listDiscovery) EnclaveID() string           { return "test" }
func (d listDiscovery) Resolve(_ context.Context, sel state.Selector) ([]discovery.Container, error) {
	var out []discovery.Container
	for _, c := range d {
		if sel.All || containsValue(sel.Match["id"], c.Name) {
			out = append(out, c)
		}
	}
	return out, nil
}
func (d listDiscovery) ResolveGroups(ctx context.Context, sels []state.Selector) ([][]discovery.Container, error) {
	out := make([][]discovery.Container, 0, len(sels))
	for _, sel := range sels {
		g, _ := d.Resolve(ctx, sel)
		out = append(out, g)
	}
	return out, nil
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func serve(ctx context.Context, svc *service, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	switch path {
	case "/v1/state/clear":
		svc.handleClear(rec, req)
	default:
		svc.handlePutState(rec, req)
	}
	return rec
}

func requireStatus(t *testing.T, svc *service, method, path, body string, want int) {
	t.Helper()
	rec := serve(context.Background(), svc, method, path, body)
	require.Equal(t, want, rec.Code, "%s %s: %s", method, path, rec.Body.String())
}
