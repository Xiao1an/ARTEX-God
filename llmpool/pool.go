package llmpool

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/llmerrors"
	"github.com/Autumn-27/norma/llm"
)

// Member is one LLM profile in the chain, already built into a provider (wrapped
// with the recorder by the caller, so a failed attempt is still recorded under
// its own profile name).
type Member struct {
	ID       int64  // llm_profiles.id
	Name     string // profile name, for logs / UI
	Model    string
	Format   string // "anthropic" | "openai"
	Priority int    // the profile's configured priority (display only)
	Active   bool   // is_default (display only)
	// Rank is the ordering key the caller assigned: higher goes first, and members
	// sharing a Rank take turns leading (load-spreading across duplicate keys).
	// The caller encodes "active profile heads the chain" as a Rank above every
	// user-settable priority, so this type needs no policy of its own.
	Rank int
	// WindowTokens is the profile's context window in tokens. A member whose
	// window can't hold the request is skipped rather than made to fail on it.
	WindowTokens  int
	Prov          llm.Provider
	RetryAttempts int
	RetryInterval time.Duration
	// Rules is this member's resolved per-profile error policy (already overlaid
	// on the global rules by the caller). Empty = fall back to the pool's global
	// rules, so a profile without its own rules behaves exactly as before.
	Rules []llmerrors.Rule
}

// RankActive is the Rank the caller gives the chain head (the active profile, or
// an explicitly bound one) so it always outranks any configured priority.
const RankActive = int(^uint(0)>>1) - 1

// ErrExhausted is returned when every member of the chain failed.
var ErrExhausted = errors.New("LLM 轮询：所有配置均不可用")

// Pool is an llm.Provider that fails over across an ordered chain of members.
// It is safe for concurrent use: members are immutable after construction and
// all mutable state lives in the shared Registry.
type Pool struct {
	members []*Member // in chain order (active first, then priority DESC)
	health  *Registry
	rr      atomic.Uint64 // rotates the starting point within an equal-priority group
	rules   []llmerrors.Rule
}

// New builds a Pool over members (already in chain order). Returns nil when the
// chain is empty. A single-member chain is still a valid Pool — it just behaves
// exactly like the bare provider.
func New(members []*Member, health *Registry) *Pool {
	return NewWithPolicy(members, health, nil)
}

func NewWithPolicy(members []*Member, health *Registry, rules []llmerrors.Rule) *Pool {
	if len(members) == 0 {
		return nil
	}
	if health == nil {
		health = NewRegistry(nil, nil)
	}
	return &Pool{members: members, health: health, rules: append([]llmerrors.Rule(nil), rules...)}
}

// Members returns the chain in order (read-only).
func (p *Pool) Members() []*Member { return p.members }

// Head returns the first member of the chain.
func (p *Pool) Head() *Member { return p.members[0] }

// Stream implements llm.Provider with failover.
//
// The one hard rule: a member may only be abandoned BEFORE it has yielded any
// event. Once text or a tool_use has reached the caller, re-sending the same
// request to another model would duplicate output and corrupt the conversation
// history — so a mid-stream failure is surfaced as-is and left to the agent
// harness's resume logic. Fortunately the failures this exists for (402 no
// credit, 401 bad key, 429, 5xx) all surface during request establishment,
// before the body is read, so they always land in the safe window.
func (p *Pool) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	order := p.order(req)
	return func(yield func(llm.StreamEvent, error) bool) {
		var lastErr error
		for i, m := range order {
			var failed error
			var decision llmerrors.Decision
			retries, backoff := memberRetryPolicy(m)
			for attempt := 0; ; attempt++ {
				emitted, retry := false, false
				failed, decision = nil, llmerrors.Decision{}
				for ev, err := range m.Prov.Stream(ctx, req) {
					if err != nil && !emitted {
						decision = llmerrors.Decide(memberRules(m, p.rules), err)
						if decision.Found {
							switch decision.Action {
							case llmerrors.ActionRetry:
								if attempt < retries && ctx.Err() == nil {
									retry = true
									failed = err
									break
								}
								failed = err // retries exhausted: fall over
							case llmerrors.ActionFailover:
								failed = err
							case llmerrors.ActionReject:
								yield(llm.StreamEvent{}, err)
								return
							}
						} else if shouldFailover(ctx, err) {
							failed = err
						} else {
							yield(ev, err)
							return
						}
						break
					}
					emitted = true
					if !yield(ev, err) {
						return
					}
					if err != nil {
						return
					}
				}
				if retry {
					d := backoff(attempt)
					log.Printf("[llmpool] 配置 %q(%s) %v 后同配置重试 (%d/%d): %s", m.Name, m.Model, d, attempt+1, retries, trimErr(failed))
					if sleepContext(ctx, d) {
						yield(llm.StreamEvent{}, ctx.Err())
						return
					}
					continue
				}
				if failed == nil {
					p.health.Pass(m.ID)
					return
				}
				break
			}
			lastErr = failed
			hard := isHardFailure(failed)
			if decision.Found {
				hard = decision.Hard
			}
			if p.health.Trip(m.ID, trimErr(failed), hard) {
				log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(failed))
			}
			if i+1 < len(order) {
				n := order[i+1]
				log.Printf("[llmpool] LLM 故障转移：%q(%s) → %q(%s)，原因：%s",
					m.Name, m.Model, n.Name, n.Model, trimErr(failed))
			}
		}
		if lastErr == nil {
			lastErr = ErrExhausted
		}
		log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
		yield(llm.StreamEvent{}, fmt.Errorf("%w：%v", ErrExhausted, lastErr))
	}
}

// Complete implements llm.Provider with failover for non-streaming calls. A
// non-streaming request is atomic — it never delivers partial output — so every
// failover-eligible failure lands in the safe window and the next member can be
// tried without risk of duplicated output. Mirrors Stream's health-tripping and
// chain-exhaustion behavior.
func (p *Pool) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	order := p.order(req)
	var lastErr error
	for i, m := range order {
		var err error
		var decision llmerrors.Decision
		retries, backoff := memberRetryPolicy(m)
		for attempt := 0; ; attempt++ {
			msg, sr, usage, callErr := m.Prov.Complete(ctx, req)
			if callErr == nil {
				p.health.Pass(m.ID)
				return msg, sr, usage, nil
			}
			err = callErr
			decision = llmerrors.Decide(memberRules(m, p.rules), err)
			if decision.Found && decision.Action == llmerrors.ActionRetry && attempt < retries && ctx.Err() == nil {
				d := backoff(attempt)
				log.Printf("[llmpool] 配置 %q(%s) %v 后同配置重试 (%d/%d): %s", m.Name, m.Model, d, attempt+1, retries, trimErr(err))
				if sleepContext(ctx, d) {
					return llm.Message{}, "", llm.Usage{}, ctx.Err()
				}
				continue
			}
			if decision.Found {
				if decision.Action == llmerrors.ActionReject {
					p.health.Pass(m.ID)
					return llm.Message{}, "", llm.Usage{}, err
				}
				break // failover, or retry exhausted
			}
			if !shouldFailover(ctx, err) {
				p.health.Pass(m.ID)
				return llm.Message{}, "", llm.Usage{}, err
			}
			break
		}
		lastErr = err
		hard := isHardFailure(err)
		if decision.Found {
			hard = decision.Hard
		}
		if p.health.Trip(m.ID, trimErr(err), hard) {
			log.Printf("[llmpool] 配置 %q(%s) 已熔断：%s", m.Name, m.Model, trimErr(err))
		}
		if i+1 < len(order) {
			n := order[i+1]
			log.Printf("[llmpool] LLM 故障转移：%q(%s) → %q(%s)，原因：%s",
				m.Name, m.Model, n.Name, n.Model, trimErr(err))
		}
	}
	if lastErr == nil {
		lastErr = ErrExhausted
	}
	log.Printf("[llmpool] 轮询链已耗尽(%d 个配置全部失败)，最后错误：%s", len(order), trimErr(lastErr))
	return llm.Message{}, "", llm.Usage{}, fmt.Errorf("%w：%v", ErrExhausted, lastErr)
}

// order picks the members to try, in order: skip those in a cooling-off window
// and those whose context window can't hold this request, then rotate within each
// equal-priority group so same-priority profiles share the load. Never returns an
// empty slice — if everything is filtered out, the head of the chain is tried
// anyway, since stalling the engine is worse than one more failed request.
func (p *Pool) order(req llm.CompletionRequest) []*Member {
	est := estimateTokens(req)
	var open []*Member
	for _, m := range p.members {
		if p.health.IsOpen(m.ID) {
			continue
		}
		if m.WindowTokens > 0 && est > m.WindowTokens {
			continue // would 400 on length — not a useful failover target
		}
		open = append(open, m)
	}
	if len(open) == 0 {
		return p.members[:1] // last resort: probe the head rather than stall
	}
	return rotateGroups(open, p.rr.Add(1)-1)
}

// rotateGroups rotates each run of equal-ranked members by n, so profiles sharing
// a priority take turns going first (free load-spreading across duplicate keys).
// The chain head has its own Rank and always stays at the front.
func rotateGroups(in []*Member, n uint64) []*Member {
	out := make([]*Member, 0, len(in))
	for i := 0; i < len(in); {
		j := i + 1
		for j < len(in) && in[j].Rank == in[i].Rank {
			j++
		}
		g := in[i:j]
		if len(g) > 1 {
			off := int(n % uint64(len(g)))
			for k := range g {
				out = append(out, g[(k+off)%len(g)])
			}
		} else {
			out = append(out, g...)
		}
		i = j
	}
	return out
}

// statusOf returns the HTTP status carried by err, or 0 if it isn't one.
// memberRules returns the member's own error rules if it has any, otherwise the
// pool's global rules. (A member's rules are already overlaid on global by the
// caller, so this is a simple pick, not a merge.)
func memberRules(m *Member, global []llmerrors.Rule) []llmerrors.Rule {
	if len(m.Rules) > 0 {
		return m.Rules
	}
	return global
}

func statusOf(err error) int {
	return llmerrors.StatusOf(err)
}

func memberRetryPolicy(m *Member) (int, func(int) time.Duration) {
	retries := m.RetryAttempts
	if retries == 0 {
		retries = 2
	}
	if retries < 0 {
		retries = 0
	}
	return retries, func(attempt int) time.Duration {
		if m.RetryInterval > 0 {
			return m.RetryInterval
		}
		d := 500 * time.Millisecond * time.Duration(1<<min(attempt, 3))
		if d > 4*time.Second {
			return 4 * time.Second
		}
		return d
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return true
	case <-t.C:
		return false
	}
}

// shouldFailover reports whether err justifies trying the next profile.
//
// Never fails over on context cancellation — that's the user stopping a task or a
// task-level timeout, and burning a backup key on it would both waste credit and
// pollute the run's termination diagnosis. Never on 400 either: a malformed or
// over-long request fails identically everywhere.
func shouldFailover(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch code := statusOf(err); {
	case code == 0:
		return true // no status → transport-level failure (reset / DNS / timeout)
	case code == 400:
		return false // bad or over-long request: identical everywhere
	case code == 401, code == 402, code == 403, code == 404, code == 408, code == 429:
		return true
	case code >= 500:
		return true
	}
	return false
}

// isHardFailure reports whether the failure is deterministic (the profile will
// keep failing until a human fixes it) rather than transient. Hard failures open
// the breaker on the first occurrence.
func isHardFailure(err error) bool {
	switch statusOf(err) {
	case 401, 402, 403, 404:
		return true
	}
	return false
}

// trimErr shortens an error for logs/UI — provider bodies can be long.
func trimErr(err error) string {
	s := strings.TrimSpace(strings.ReplaceAll(err.Error(), "\n", " "))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// estimateTokens roughly sizes a request so members whose context window clearly
// can't hold it are skipped. Deliberately crude (~3.5 chars/token) and biased to
// over-estimate slightly; it only needs to tell "fits" from "nowhere near".
func estimateTokens(req llm.CompletionRequest) int {
	n := 0
	for _, s := range req.System {
		n += len(s)
	}
	for _, m := range req.Messages {
		n += blocksLen(m.Content)
	}
	for _, t := range req.Tools {
		// InputSchema is a decoded map, so its serialized size isn't available
		// cheaply — charge a flat ~120 chars per top-level property instead.
		n += len(t.Name) + len(t.Description) + len(t.InputSchema)*120
	}
	return n * 2 / 7 // ≈ len/3.5
}

func blocksLen(bs []llm.ContentBlock) int {
	n := 0
	for _, b := range bs {
		n += len(b.Text) + len(b.Thinking) + len(b.Input) + len(b.Name)
		if len(b.Content) > 0 {
			n += blocksLen(b.Content)
		}
	}
	return n
}
