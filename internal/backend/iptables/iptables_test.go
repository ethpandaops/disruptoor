package iptables

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/disruptoor/internal/backend"
	"github.com/ethpandaops/disruptoor/internal/discovery"
)

// recorder is a netns.Enterer that records every iptables call as "pid: args".
// With failFlush set, every flush fails as a canceled command would.
type recorder struct {
	calls     []string
	failFlush bool
}

func (r *recorder) Run(_ context.Context, pid int, _ string, args ...string) ([]byte, []byte, error) {
	r.calls = append(r.calls, strings.Join(append([]string{itoa(pid) + ":"}, args...), " "))
	if r.failFlush && args[0] == "-F" {
		return nil, nil, context.Canceled
	}
	return nil, nil, nil
}

func itoa(i int) string { return string(rune('0' + i)) }

func beacon(id string, pid int, ip string) discovery.Container {
	return discovery.Container{
		ID: id, Name: id, PID: pid,
		Labels: map[string]string{"com.kurtosistech.custom.ethereum-package.client-type": "beacon"},
		IPs:    []net.IP{net.ParseIP(ip)},
		Ports:  []discovery.Port{{Name: "tcp-discovery", Number: 9000, Protocol: "TCP"}},
	}
}

func partition(a, b discovery.Container) []backend.ResolvedPartition {
	return []backend.ResolvedPartition{{
		Name: "runs", Groups: [][]discovery.Container{{a}, {b}}, Scope: []string{"cl_p2p"}, Symmetric: true,
	}}
}

func index(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}

func TestApplyDropsIngressToo(t *testing.T) {
	rec := &recorder{}
	svc := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), rec, nil)
	a, b := beacon("a", 1, "10.0.0.1"), beacon("b", 2, "10.0.0.2")
	require.NoError(t, svc.Apply(context.Background(), partition(a, b)))

	// A member whose peer lost its rules (a restarted container) still refuses the peer's connections.
	require.NotEqual(t, -1, index(rec.calls, "1: -A DISRUPTOOR-B-IN -p tcp -s 10.0.0.2 --dport 9000 -j DROP -m comment --comment disruptoor:runs"))
	require.NotEqual(t, -1, index(rec.calls, "1: -A DISRUPTOOR-B -p tcp -d 10.0.0.2 --dport 9000 -j DROP -m comment --comment disruptoor:runs"))
	require.NotEqual(t, -1, index(rec.calls, "2: -C INPUT -j DISRUPTOOR-B-IN"))
}

func TestReapplyInstallsBeforeFlushing(t *testing.T) {
	rec := &recorder{}
	svc := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), rec, nil)
	a, b := beacon("a", 1, "10.0.0.1"), beacon("b", 2, "10.0.0.2")
	require.NoError(t, svc.Apply(context.Background(), partition(a, b)))
	rec.calls = nil
	require.NoError(t, svc.Apply(context.Background(), partition(a, b)))

	installed := index(rec.calls, "1: -A DISRUPTOOR -p tcp -d 10.0.0.2 --dport 9000 -j DROP -m comment --comment disruptoor:runs")
	flushedOld := index(rec.calls, "1: -F DISRUPTOOR-B")
	require.NotEqual(t, -1, installed)
	require.NotEqual(t, -1, flushedOld)
	require.Less(t, installed, flushedOld, "the old rules must stay until the new ones are in")

	// Removing the partition flushes the active set.
	rec.calls = nil
	require.NoError(t, svc.Apply(context.Background(), nil))
	require.NotEqual(t, -1, index(rec.calls, "1: -F DISRUPTOOR"))
	require.NotEqual(t, -1, index(rec.calls, "2: -F DISRUPTOOR-IN"))
}

// Rules that a failed flush left behind are flushed by the next Apply even
// when their containers are not in its plan, and are never forgotten.
func TestFailedFlushIsRetried(t *testing.T) {
	rec := &recorder{}
	svc := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), rec, nil)
	a, b := beacon("a", 1, "10.0.0.1"), beacon("b", 2, "10.0.0.2")
	c, d := beacon("c", 3, "10.0.0.3"), beacon("d", 4, "10.0.0.4")
	require.NoError(t, svc.Apply(context.Background(), partition(a, b))) // rules in DISRUPTOOR-B

	rec.failFlush = true
	require.Error(t, svc.Apply(context.Background(), nil))
	require.Error(t, svc.Clear(context.Background()))

	rec.failFlush = false
	rec.calls = nil
	require.NoError(t, svc.Apply(context.Background(), partition(c, d))) // fills DISRUPTOOR-B again
	for _, want := range []string{"1: -F DISRUPTOOR-B", "1: -F DISRUPTOOR-B-IN", "2: -F DISRUPTOOR-B"} {
		require.NotEqual(t, -1, index(rec.calls, want), "%s missing from %v", want, rec.calls)
	}
	require.Less(t, index(rec.calls, "1: -F DISRUPTOOR-B"),
		index(rec.calls, "3: -A DISRUPTOOR-B -p tcp -d 10.0.0.4 --dport 9000 -j DROP -m comment --comment disruptoor:runs"))

	rec.calls = nil
	require.NoError(t, svc.Clear(context.Background()))
	require.NotEqual(t, -1, index(rec.calls, "3: -F DISRUPTOOR-B"))
	require.Equal(t, -1, index(rec.calls, "1: -F DISRUPTOOR-B"), "a's chains were flushed already")
}
