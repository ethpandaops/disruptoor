// Package iptables installs hard partitions inside target containers'
// network namespaces. It owns two pairs of named chains per netns, one
// jumped to from OUTPUT and one from INPUT; clear flushes those chains and
// nothing else, so unrelated rules the user added by hand survive.
package iptables

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/ethpandaops/disruptoor/internal/backend"
	"github.com/ethpandaops/disruptoor/internal/discovery"
	"github.com/ethpandaops/disruptoor/internal/netns"
	"github.com/ethpandaops/disruptoor/internal/runner"
	"github.com/ethpandaops/disruptoor/internal/scope"
)

// ChainName is the first of the netfilter chains disruptoor owns. We never
// touch rules outside its chains, and clear is just a flush of them.
const ChainName = "DISRUPTOOR"

// chainSet is one generation of rules: egress drops jumped to from OUTPUT and
// the mirrored ingress drops jumped to from INPUT. Apply fills the idle set
// and only then flushes the active one, so a member is never without rules
// while a partition is replaced.
type chainSet struct{ out, in string }

var chainSets = [2]chainSet{
	{out: ChainName, in: ChainName + "-IN"},
	{out: ChainName + "-B", in: ChainName + "-B-IN"},
}

// Service applies and clears partition rules across many target netnses.
type Service interface {
	Start(ctx context.Context) error
	Stop() error
	Apply(ctx context.Context, plan []backend.ResolvedPartition) error
	Clear(ctx context.Context) error
}

// NewService constructs an iptables backend. enterer runs commands inside
// target netnses; recoverTargets is the set of containers whose chains we
// should attempt to flush at startup (typical: every user-service in the
// enclave) so a stale disruptoor restart doesn't leave orphaned rules.
func NewService(logger *slog.Logger, enterer netns.Enterer, recoverTargets func(ctx context.Context) ([]discovery.Container, error)) Service {
	return &service{
		logger:         logger.With(slog.String("component", "iptables")),
		enterer:        enterer,
		recoverTargets: recoverTargets,
	}
}

type service struct {
	logger         *slog.Logger
	enterer        netns.Enterer
	recoverTargets func(ctx context.Context) ([]discovery.Container, error)

	mu sync.Mutex
	// dirty[i] lists the containers whose chainSets[i] chains may hold rules.
	// A container leaves it only once those chains are flushed: both sets
	// stay jumped to, so a forgotten rule would keep dropping traffic.
	dirty  [2][]discovery.Container
	active int // index into chainSets of the set holding the current rules
	// noComment is set once a kernel lacks the xt_comment match; rules then go in unlabelled.
	// The label is informational only: clearing flushes the whole chain.
	noComment bool
}

func (s *service) Start(ctx context.Context) error {
	if s.recoverTargets == nil {
		return nil
	}
	targets, err := s.recoverTargets(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "startup recovery: list targets failed",
			slog.String("error", err.Error()))
		return nil
	}
	for _, c := range targets {
		for _, set := range chainSets {
			if err := s.flushSetBestEffort(ctx, c, set); err != nil {
				s.logger.DebugContext(ctx, "startup recovery: flush failed (likely no chain)",
					slog.String("container", c.Name),
					slog.String("error", err.Error()))
			}
		}
	}
	s.logger.InfoContext(ctx, "startup recovery complete",
		slog.Int("containers", len(targets)))
	return nil
}

func (s *service) Stop() error { return nil }

// Apply installs plan in the idle chain set on every target, then flushes
// the previously active set everywhere, so replacing a partition (or
// re-applying it after a member restarted) never opens a gap.
func (s *service) Apply(ctx context.Context, plan []backend.ResolvedPartition) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, p := range plan {
		if !p.Symmetric {
			return fmt.Errorf("partition %q: asymmetric not supported in v0", p.Name)
		}
	}

	oldIdx, nextIdx := s.active, 1-s.active
	old, next := chainSets[oldIdx], chainSets[nextIdx]
	newTargets := backend.AllTargets(plan)

	// The idle set holds no applied rules, but an apply or clear that failed
	// may have left some there on containers outside this plan; ensureSet
	// only flushes the plan's own members, so flush the others first.
	stale := subtractTargets(s.dirty[nextIdx], newTargets)
	remaining, err := s.clearTargetsLocked(ctx, stale, next)
	// Record the cleanup surface BEFORE we mutate any container's netfilter
	// state: if we fail partway through, Clear() must still reach every
	// chain we touched as well as the ones still holding the old rules.
	// The plan's entries come first so a restarted member's new PID wins.
	s.dirty[nextIdx] = unionTargets(newTargets, remaining)
	if err != nil {
		return fmt.Errorf("clear leftovers: %w", err)
	}

	for _, target := range newTargets {
		if err := s.ensureSet(ctx, target, next); err != nil {
			return fmt.Errorf("ensure chains on %s: %w", target.Name, err)
		}
	}
	for _, p := range plan {
		if err := s.applyPartition(ctx, p, next); err != nil {
			return fmt.Errorf("partition %q: %w", p.Name, err)
		}
	}
	s.active = nextIdx

	// Also flush the plan's members, which may carry rules in the old set
	// from before a restart of disruptoor.
	s.dirty[oldIdx], err = s.clearTargetsLocked(ctx, unionTargets(newTargets, s.dirty[oldIdx]), old)
	if err != nil {
		return fmt.Errorf("clear previous: %w", err)
	}
	return nil
}

func (s *service) Clear(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	for i, set := range chainSets {
		remaining, err := s.clearTargetsLocked(ctx, s.dirty[i], set)
		s.dirty[i] = remaining
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// clearTargetsLocked flushes set's chains on every target and returns the
// targets it could not flush, which may still hold rules, with the first
// error.
func (s *service) clearTargetsLocked(ctx context.Context, targets []discovery.Container, set chainSet) ([]discovery.Container, error) {
	var remaining []discovery.Container
	var firstErr error
	for _, c := range targets {
		if err := s.flushSetBestEffort(ctx, c, set); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			remaining = append(remaining, c)
			continue
		}
		s.logger.InfoContext(ctx, "removed partition rules",
			slog.String("member", c.Name), slog.String("chain", set.out))
	}
	return remaining, firstErr
}

// ensureSet idempotently creates set's chains in the target's filter table,
// flushes them, and adds the jumps from OUTPUT and INPUT into them. -N exits
// with code 1 when the chain already exists, which we treat as success; -C
// is a check that's used to gate the -A.
func (s *service) ensureSet(ctx context.Context, c discovery.Container, set chainSet) error {
	for _, hook := range []struct{ builtin, chain string }{{"OUTPUT", set.out}, {"INPUT", set.in}} {
		_, _, err := s.enterer.Run(ctx, c.PID, "iptables", "-N", hook.chain)
		if err != nil && runner.ExitCode(err) != 1 {
			return fmt.Errorf("create chain %s: %w", hook.chain, err)
		}
		if _, _, err := s.enterer.Run(ctx, c.PID, "iptables", "-F", hook.chain); err != nil {
			return fmt.Errorf("flush chain %s: %w", hook.chain, err)
		}
		_, _, checkErr := s.enterer.Run(ctx, c.PID, "iptables", "-C", hook.builtin, "-j", hook.chain)
		if checkErr != nil {
			// not present (or some other error); try to add. Rely on the add to
			// surface a real failure.
			var xerr *exec.ExitError
			if !errors.As(checkErr, &xerr) {
				return fmt.Errorf("check %s jump: %w", hook.builtin, checkErr)
			}
			if _, _, err := s.enterer.Run(ctx, c.PID, "iptables", "-A", hook.builtin, "-j", hook.chain); err != nil {
				return fmt.Errorf("add %s jump: %w", hook.builtin, err)
			}
		}
	}
	return nil
}

// flushSetBestEffort flushes set's chains in c's netns, ignoring "no such
// chain" errors (exit code 1). The jumps are left in place — having an
// empty chain to jump to costs nothing.
func (s *service) flushSetBestEffort(ctx context.Context, c discovery.Container, set chainSet) error {
	if c.PID == 0 {
		return nil
	}
	for _, chain := range []string{set.out, set.in} {
		_, _, err := s.enterer.Run(ctx, c.PID, "iptables", "-F", chain)
		if err != nil && runner.ExitCode(err) != 1 {
			return err
		}
	}
	return nil
}

// applyPartition installs drop rules on every container in every group for
// traffic with peers in *other* groups on scope-matching ports: egress to a
// peer's ports and, mirrored, ingress from a peer to the member's own ports.
// Either side alone blocks a connection, so a member that comes back with an
// empty netns (a restarted container) stays cut off until it is re-applied.
func (s *service) applyPartition(ctx context.Context, p backend.ResolvedPartition, set chainSet) error {
	for groupIdx, group := range p.Groups {
		others := otherGroupContainers(p.Groups, groupIdx)
		for _, member := range group {
			if err := s.installMemberRules(ctx, member, others, p, set); err != nil {
				return fmt.Errorf("install on %s: %w", member.Name, err)
			}
		}
	}
	return nil
}

func (s *service) installMemberRules(ctx context.Context, member discovery.Container, peers []discovery.Container, p backend.ResolvedPartition, set chainSet) error {
	comment := "disruptoor:" + p.Name
	own := scope.FilterPorts(member, p.Scope)
	for _, peer := range peers {
		ports := scope.FilterPorts(peer, p.Scope)
		if len(ports) == 0 && len(own) == 0 {
			s.logger.DebugContext(ctx, "no in-scope ports for peer; skipping",
				slog.String("partition", p.Name),
				slog.String("peer", peer.Name))
			continue
		}
		for _, ip := range peer.IPs {
			for _, port := range ports {
				args := []string{
					"-A", set.out,
					"-p", strings.ToLower(port.Protocol),
					"-d", ip.String(),
					"--dport", strconv.Itoa(int(port.Number)),
					"-j", "DROP",
				}
				if err := s.addRule(ctx, member, args, comment); err != nil {
					return fmt.Errorf("add rule peer=%s ip=%s port=%d/%s: %w",
						peer.Name, ip, port.Number, port.Protocol, err)
				}
			}
			for _, port := range own {
				args := []string{
					"-A", set.in,
					"-p", strings.ToLower(port.Protocol),
					"-s", ip.String(),
					"--dport", strconv.Itoa(int(port.Number)),
					"-j", "DROP",
				}
				if err := s.addRule(ctx, member, args, comment); err != nil {
					return fmt.Errorf("add ingress rule peer=%s ip=%s port=%d/%s: %w",
						peer.Name, ip, port.Number, port.Protocol, err)
				}
			}
		}
	}
	s.logger.InfoContext(ctx, "installed partition rules",
		slog.String("partition", p.Name),
		slog.String("member", member.Name),
		slog.String("chain", set.out),
		slog.Int("peers", len(peers)))
	return nil
}

func unionTargets(a, b []discovery.Container) []discovery.Container {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]discovery.Container, 0, len(a)+len(b))
	for _, c := range append(append([]discovery.Container{}, a...), b...) {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		out = append(out, c)
	}
	return out
}

// subtractTargets returns the containers in a whose ID is not in b.
func subtractTargets(a, b []discovery.Container) []discovery.Container {
	drop := make(map[string]bool, len(b))
	for _, c := range b {
		drop[c.ID] = true
	}
	var out []discovery.Container
	for _, c := range a {
		if !drop[c.ID] {
			out = append(out, c)
		}
	}
	return out
}

// addRule appends a rule labelled with comment, or unlabelled on kernels without the comment match.
func (s *service) addRule(ctx context.Context, member discovery.Container, args []string, comment string) error {
	if !s.noComment {
		labelled := append(append([]string{}, args...), "-m", "comment", "--comment", comment)
		_, stderr, err := s.enterer.Run(ctx, member.PID, "iptables", labelled...)
		if err == nil || !missingCommentMatch(string(stderr)) {
			return err
		}
		s.logger.WarnContext(ctx, "iptables comment match unavailable; adding rules without labels",
			slog.String("member", member.Name))
		s.noComment = true
	}
	_, _, err := s.enterer.Run(ctx, member.PID, "iptables", args...)
	return err
}

// missingCommentMatch matches the kernel ("Extension comment revision 0 not supported") and the
// libxtables ("Couldn't load match `comment'") wordings for an unavailable comment match.
func missingCommentMatch(stderr string) bool {
	return strings.Contains(stderr, "Extension comment") || strings.Contains(stderr, "match `comment'")
}

func otherGroupContainers(groups [][]discovery.Container, exceptIdx int) []discovery.Container {
	out := make([]discovery.Container, 0, 16)
	for i, g := range groups {
		if i == exceptIdx {
			continue
		}
		out = append(out, g...)
	}
	return out
}
