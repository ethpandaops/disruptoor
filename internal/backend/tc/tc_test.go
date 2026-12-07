package tc

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethpandaops/disruptoor/internal/backend"
	"github.com/ethpandaops/disruptoor/internal/discovery"
)

// kernel is a netns.Enterer holding each pid's root qdisc. delErr, if set,
// is what every tc qdisc del returns instead.
type kernel struct {
	qdisc  map[int]string
	delErr error
}

func (k *kernel) Run(_ context.Context, pid int, _ string, args ...string) ([]byte, []byte, error) {
	switch args[1] {
	case "add":
		k.qdisc[pid] = strings.Join(args, " ")
	case "del":
		if k.delErr != nil {
			return nil, nil, k.delErr
		}
		if k.qdisc[pid] == "" {
			return nil, nil, exitError(2)
		}
		delete(k.qdisc, pid)
	}
	return nil, nil, nil
}

func exitError(code int) error {
	return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
}

func shapeAlpha(t *testing.T) (*kernel, Service) {
	t.Helper()
	k := &kernel{qdisc: map[int]string{}}
	svc := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), k, nil)
	alpha := discovery.Container{ID: "alpha", Name: "alpha", PID: 1}
	require.NoError(t, svc.Apply(context.Background(), []backend.ResolvedShaping{{
		Name: "slow", Target: []discovery.Container{alpha}, Delay: "200ms",
	}}))
	require.NotEmpty(t, k.qdisc[1])
	return k, svc
}

// A container whose qdisc could not be deleted is retried by the next Clear.
func TestClearRetriesFailedDelete(t *testing.T) {
	k, svc := shapeAlpha(t)

	k.delErr = context.Canceled
	require.Error(t, svc.Clear(context.Background()))
	require.Error(t, svc.Apply(context.Background(), nil))

	k.delErr = nil
	require.NoError(t, svc.Clear(context.Background()))
	require.Empty(t, k.qdisc[1])
}

// A container that is gone (nsenter exits 1, its netns no longer exists) has
// no qdisc left to delete.
func TestClearForgetsGoneContainer(t *testing.T) {
	k, svc := shapeAlpha(t)
	svc.(*service).gone = func(int) bool { return true }

	k.delErr = exitError(1)
	require.NoError(t, svc.Clear(context.Background()))
}

// Exit 1 from a live container (no privileges, no such interface) may leave
// the qdisc installed, so it is retried rather than forgotten.
func TestClearRetriesExitOneOnLiveContainer(t *testing.T) {
	k, svc := shapeAlpha(t)
	svc.(*service).gone = func(int) bool { return false }

	k.delErr = exitError(1)
	require.Error(t, svc.Clear(context.Background()))

	k.delErr = nil
	require.NoError(t, svc.Clear(context.Background()))
	require.Empty(t, k.qdisc[1])
}

// A container startup recovery could not clean is retried, so later requests
// report the failure instead of succeeding while shaping stays installed.
func TestStartKeepsContainersItCouldNotClean(t *testing.T) {
	alpha := discovery.Container{ID: "alpha", Name: "alpha", PID: 1}
	k := &kernel{qdisc: map[int]string{1: "netem"}, delErr: exitError(1)}
	svc := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), k,
		func(context.Context) ([]discovery.Container, error) { return []discovery.Container{alpha}, nil })
	svc.(*service).gone = func(int) bool { return false }

	require.NoError(t, svc.Start(context.Background()))
	require.Error(t, svc.Clear(context.Background()))
	require.Error(t, svc.Apply(context.Background(), nil))

	k.delErr = nil
	require.NoError(t, svc.Clear(context.Background()))
	require.Empty(t, k.qdisc[1])
}
