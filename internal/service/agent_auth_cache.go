package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/entire-vc/evc-mesh/internal/domain"
	"github.com/entire-vc/evc-mesh/internal/repository"
	"github.com/entire-vc/evc-mesh/pkg/metrics"
)

// AgentAuthCacheTTL is how long a successful key verification is trusted.
//
// The number is a deliberate trade: a rotated or deleted key that this process
// never sees an invalidation for stays usable for at most this long. Rotation
// and deletion DO invalidate explicitly (see RotateAPIKey/Delete below), so the
// window only applies to changes made by another process against the same
// database — a second API replica, or a manual UPDATE against agents.* directly.
//
// A REVOKED agent_workspace_grants connection is NOT part of that window:
// cachedGrantStillValid re-checks a grant-derived hit's revocation status on
// every request, specifically because the only way to revoke a connection as
// of task U2 is a manual UPDATE, so leaving it inside the TTL window would
// have made every revoke silently take up to the full TTL to take effect.
//
// The TTL must stay well above the agents' poll period (~60 s): with a 60 s TTL
// and -25% jitter every poll landed on an expired entry, so each one paid a
// bcrypt on a 2-core host and the fleet produced a slow-request burst every
// minute.
const AgentAuthCacheTTL = 10 * time.Minute

// agentAuthCacheMaxEntries bounds the map so a caller that presents a large
// number of distinct VALID keys cannot grow it without limit. Only successful
// authentications are ever stored, so reaching this bound requires that many
// real agents; the purge below is a safety net, not a hot path.
// authVerifyTimeout bounds one shared verification (bcrypt plus a few lookups).
const authVerifyTimeout = 30 * time.Second

const agentAuthCacheMaxEntries = 8192

// cachedAuthEntry is one verified (workspaceSlug, apiKey) -> agent result.
//
// agent is a private copy: Authenticate hands every caller its own copy, so a
// caller mutating the returned struct can never corrupt what the next caller
// sees.
type cachedAuthEntry struct {
	agent     domain.Agent
	expiresAt time.Time
}

// cachedAgentAuth decorates an AgentService with an in-process cache of
// successful API-key verifications.
//
// Why this exists: Authenticate ends in bcrypt.CompareHashAndPassword against a
// cost-12 hash, which is ~163 ms of pure CPU — measured as 87% of the wall time
// of the single most frequent authenticated endpoint (GET /agents/me/tasks) and
// ~56% of all API time across the fleet. bcrypt is deliberately slow; the fix at
// this layer is to stop paying it on every request from an already-verified key.
//
// What is NOT cached: failures. A wrong secret still costs a full bcrypt
// comparison, by design — caching negatives would let an unauthenticated caller
// pick the map's keys. Removing the cost of a failed comparison needs the key
// scheme itself to change (HMAC-SHA256 instead of bcrypt); that is a separate
// change.
//
// Every method other than Authenticate/RotateAPIKey/Delete is inherited
// unchanged from the embedded AgentService.
type cachedAgentAuth struct {
	AgentService

	mu sync.RWMutex
	// entries is keyed by HMAC-SHA256 of (workspaceSlug, apiKey) — never by the
	// raw key, so a heap dump or a map iteration in a debugger does not hand
	// over live credentials.
	entries map[[sha256.Size]byte]cachedAuthEntry
	// byAgent maps agent ID -> its cache keys, so rotation and deletion can
	// evict without knowing the raw key. An agent normally has exactly one
	// live key, but a rotation racing with an in-flight request can briefly
	// leave two.
	byAgent map[uuid.UUID]map[[sha256.Size]byte]struct{}

	ttl time.Duration
	// flight collapses concurrent misses for one key into a single inner
	// Authenticate, so N parallel requests from the same agent pay one bcrypt.
	flight singleflight.Group
	// validGate batches the per-hit validity re-check, see validBatch.
	validGate validGate
	// jitter shortens a TTL by a random amount; tests swap in a no-op to drive
	// expiry on an exact clock.
	jitter func(ttl time.Duration) time.Duration
	// now is injectable so tests can drive expiry without sleeping.
	now func() time.Time
}

// NewCachedAgentAuth wraps inner so that repeated requests carrying an
// already-verified API key skip the bcrypt comparison for ttl.
//
// A ttl <= 0 selects AgentAuthCacheTTL.
func NewCachedAgentAuth(inner AgentService, ttl time.Duration) AgentService {
	if ttl <= 0 {
		ttl = AgentAuthCacheTTL
	}
	return &cachedAgentAuth{
		AgentService: inner,
		entries:      make(map[[sha256.Size]byte]cachedAuthEntry),
		byAgent:      make(map[uuid.UUID]map[[sha256.Size]byte]struct{}),
		ttl:          ttl,
		now:          time.Now,
		jitter:       jitterTTL,
	}
}

// processAuthCacheSalt is generated once, at process start, and used as the
// HMAC key for agentAuthCacheKey below.
//
// A bare SHA-256 digest of (workspaceSlug, apiKey) is a stable, portable
// identifier for that key: the same input reproduces the same digest in any
// process, in a core dump, or years later. HMAC with a random per-process
// salt removes that property — the digest is only meaningful inside the
// process that generated it, and a new process (a redeploy, a restart)
// invalidates every previously-computed digest. This is the map key for an
// in-process cache only (never stored, transmitted, or compared against
// untrusted input), so the digest was never a password hash in the sense
// CodeQL's go/weak-sensitive-data-hashing rule targets; HMAC is applied here
// anyway because it removes the finding for real instead of asserting why it
// doesn't apply.
var processAuthCacheSalt = mustRandomSalt(32)

func mustRandomSalt(n int) []byte {
	salt := make([]byte, n)
	if _, err := rand.Read(salt); err != nil {
		// crypto/rand failing means the process has no working source of
		// randomness at all — nothing downstream (session tokens, API keys)
		// would be safe either, so fail loudly at startup rather than run
		// with a predictable salt.
		panic("agent_auth_cache: crypto/rand unavailable: " + err.Error())
	}
	return salt
}

// agentAuthCacheKey derives the map key for a (workspaceSlug, apiKey) pair.
//
// The slug is part of the digest, not just a prefix of the key: Authenticate
// takes it as its own argument and resolves the workspace from it, so keying on
// the API key alone would let a hit computed for one slug answer a request made
// under another.
func agentAuthCacheKey(workspaceSlug, apiKey string) [sha256.Size]byte {
	h := hmac.New(sha256.New, processAuthCacheSalt)
	h.Write([]byte(workspaceSlug))
	// NUL separator: without it ("ab","c") and ("a","bc") hash identically.
	h.Write([]byte{0})
	h.Write([]byte(apiKey))
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Authenticate returns the cached agent for a key verified within the TTL, and
// otherwise delegates to the wrapped service and caches a success.
//
// Every hit gets a fresh validity re-check (cachedAuthStillValid) before
// being trusted — see that method's doc for what it covers and why a cache
// hit alone is not enough for either half.
func (c *cachedAgentAuth) Authenticate(ctx context.Context, workspaceSlug, apiKey string) (*domain.Agent, error) {
	key := agentAuthCacheKey(workspaceSlug, apiKey)
	now := c.now()

	if agent, ok := c.lookup(key, now); ok {
		if c.cachedAuthStillValidShared(ctx, key, agent) {
			metrics.RecordAgentAuth("hit")
			return agent, nil
		}
		// The grant backing this entry reads as revoked, or its workspace as
		// deleted (or the freshness check itself failed — see
		// cachedAuthStillValid) — evict and fall through to a full, uncached
		// Authenticate below, so the denial (or success) comes from the one
		// place that already knows how to construct it, instead of being
		// synthesized here a second time.
		c.evict(key, agent.ID)
	}

	// Misses for one key share a single verification. Failures are shared too
	// but never stored, same as before. Each caller gets its own copy.
	//
	// The shared call must not belong to the first caller: its request context
	// being canceled would fail every waiter. It runs detached with its own
	// deadline, and each caller still gives up on its own ctx.
	ch := c.flight.DoChan(string(key[:]), func() (any, error) {
		vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), authVerifyTimeout)
		defer cancel()
		a, err := c.AgentService.Authenticate(vctx, workspaceSlug, apiKey)
		if err != nil {
			return nil, err
		}
		c.store(key, a, now)
		return a, nil
	})
	var res singleflight.Result
	select {
	case res = <-ch:
	case <-ctx.Done():
		metrics.RecordAgentAuth("miss")
		return nil, ctx.Err()
	}
	v, err := res.Val, res.Err
	metrics.RecordAgentAuth("miss")
	if err != nil {
		return nil, err
	}
	shared := *(v.(*domain.Agent))
	return &shared, nil
}

// validBatch is one run of the freshness checks plus everyone waiting on it.
type validBatch struct {
	agent domain.Agent
	done  chan struct{}
	ok    bool
}

// validGate coalesces the freshness checks of concurrent hits for one cache key
// without ever handing a request an answer computed before it arrived.
//
// A request that arrives while a run is executing may NOT join it: that run may
// already have read "valid" before a revocation committed. It joins the next
// run instead, which starts only after the current one finishes, so every
// waiter's result comes from a check that began after the waiter did. A burst
// therefore costs at most two runs per key, not one per request.
type validGate struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]*validState
}

type validState struct {
	running *validBatch
	next    *validBatch
}

// cachedAuthStillValidShared runs the freshness checks for a cache hit, sharing
// them only with requests that arrived before the run started.
func (c *cachedAgentAuth) cachedAuthStillValidShared(ctx context.Context, key [sha256.Size]byte, agent *domain.Agent) bool {
	g := &c.validGate
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[[sha256.Size]byte]*validState)
	}
	st := g.m[key]
	var b *validBatch
	switch {
	case st == nil:
		b = &validBatch{agent: *agent, done: make(chan struct{})}
		g.m[key] = &validState{running: b}
		go c.runValidBatch(key, b)
	case st.next != nil:
		b = st.next
	default:
		b = &validBatch{agent: *agent, done: make(chan struct{})}
		st.next = b
	}
	g.mu.Unlock()

	select {
	case <-b.done:
		return b.ok
	case <-ctx.Done():
		return false
	}
}

// runValidBatch executes b detached from any single caller's context (one
// canceled request must not fail the others), then starts the queued batch.
//
// Invariant: callers only ever join the QUEUED batch (st.next), never st.running,
// so a running or finished batch is unreachable to a new arrival. The gate state
// advances under the lock before b.done is closed, which keeps that true even
// for a caller scheduled between the check finishing and its result publishing.
func (c *cachedAgentAuth) runValidBatch(key [sha256.Size]byte, b *validBatch) {
	ctx, cancel := context.WithTimeout(context.Background(), authVerifyTimeout)
	b.ok = c.stillValidUncoalesced(ctx, &b.agent)
	cancel()

	g := &c.validGate
	g.mu.Lock()
	st := g.m[key]
	var next *validBatch
	if st.next == nil {
		delete(g.m, key)
	} else {
		next = st.next
		st.running, st.next = next, nil
	}
	g.mu.Unlock()

	close(b.done)
	if next != nil {
		go c.runValidBatch(key, next)
	}
}

// stillValidUncoalesced re-checks a cache hit's continuing validity directly
// against the database before trusting it — two independent things, both
// skipped by construction on a hit:
//
//  1. Grant revocation (task U2 AC4): a grant-derived hit
//     (agent.GrantID != nil) can have been revoked by ANY process against the
//     same database — as of U2 the ONLY revoke path is a direct SQL UPDATE
//     (U3 adds an API) — and nothing calls InvalidateAgent for that.
//     RotateAPIKey/Delete below cover the two cases THIS process can be told
//     about explicitly; this covers everything else.
//  2. Workspace soft-delete: Authenticate resolves the
//     workspace via workspaceRepo.GetBySlug/GetByID, both of which already
//     filter deleted_at IS NULL — but a hit skips Authenticate entirely, so a
//     workspace soft-deleted mid-TTL kept answering from a still-warm entry
//     as if it still existed. Unlike the revocation half, this applies to
//     EVERY hit, grant-derived or legacy — a legacy entry's agent has a home
//     workspace that can be soft-deleted exactly the same way.
//
// Both checks are one indexed-by-PK lookup apiece instead of zero. That cost
// is cheap next to the ~163ms bcrypt compare the cache exists to avoid in the
// first place, so caching's whole reason to exist survives.
//
// On an error from either check, the entry is NOT trusted: "couldn't tell" is
// treated the same as "looks bad", so a transient failure here narrows to
// "fall through to the uncached path" rather than "silently keep serving a
// key we could not actually verify is still good".
func (c *cachedAgentAuth) stillValidUncoalesced(ctx context.Context, agent *domain.Agent) bool {
	if wsChecker, ok := c.AgentService.(WorkspaceDeletionChecker); ok {
		deleted, err := wsChecker.IsWorkspaceDeleted(ctx, agent.WorkspaceID)
		if err != nil || deleted {
			return false
		}
	}

	if agent.KeyID != nil {
		if keyChecker, ok := c.AgentService.(AgentKeyRevocationChecker); ok {
			revoked, err := keyChecker.IsAgentKeyRevoked(ctx, *agent.KeyID)
			if err != nil || revoked {
				return false
			}
		}
	} else if staleChecker, ok := c.AgentService.(PrimaryKeyStaleChecker); ok {
		// A login with the original key: replaced or revoked on another instance?
		stale, err := staleChecker.IsPrimaryKeyStale(ctx, agent.ID, agent.APIKeySHA256)
		if err != nil || stale {
			return false
		}
	}

	if agent.GrantID == nil {
		return true
	}
	if stateChecker, ok := c.AgentService.(GrantStateChecker); ok {
		// Revocation AND role: a role change committed by any process must
		// apply to the very next request on a warm entry. A role mismatch
		// reads as "not valid" so the caller evicts and re-authenticates.
		revoked, role, err := stateChecker.GrantState(ctx, *agent.GrantID)
		if err != nil || revoked {
			return false
		}
		return role == "" || role == agent.WorkspaceRole
	}
	grantChecker, ok := c.AgentService.(GrantRevocationChecker)
	if !ok {
		return true
	}
	revoked, err := grantChecker.IsGrantRevoked(ctx, *agent.GrantID)
	if err != nil {
		return false
	}
	return !revoked
}

// evict drops a single cache entry, same locking as InvalidateAgent below but
// scoped to one key instead of every key an agent has cached.
func (c *cachedAgentAuth) evict(key [sha256.Size]byte, agentID uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteEntryLocked(key, agentID)
}

// lookup returns a copy of the cached agent when the entry is present, unexpired
// as a cache entry, and the agent's own key has not expired in the meantime.
//
// The second check matters: the entry is valid for ttl, but the KEY carries its
// own ExpiresAt, and the uncached path rejects an expired key. Without
// re-checking here a key that expires mid-TTL would keep working until the entry
// aged out.
func (c *cachedAgentAuth) lookup(key [sha256.Size]byte, now time.Time) (*domain.Agent, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return nil, false
	}
	if entry.agent.IsKeyExpiredAt(now) {
		return nil, false
	}
	agent := entry.agent // copy out from under the map
	return &agent, true
}

// store records a successful verification.
func (c *cachedAgentAuth) store(key [sha256.Size]byte, agent *domain.Agent, now time.Time) {
	if agent == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) >= agentAuthCacheMaxEntries {
		c.purgeExpiredLocked(now)
		if len(c.entries) >= agentAuthCacheMaxEntries {
			// Still full of live entries: drop everything rather than grow
			// without bound. The cost is one bcrypt per active agent.
			c.entries = make(map[[sha256.Size]byte]cachedAuthEntry)
			c.byAgent = make(map[uuid.UUID]map[[sha256.Size]byte]struct{})
		}
	}

	c.entries[key] = cachedAuthEntry{agent: *agent, expiresAt: now.Add(c.jitteredTTL())}
	keys, ok := c.byAgent[agent.ID]
	if !ok {
		keys = make(map[[sha256.Size]byte]struct{}, 1)
		c.byAgent[agent.ID] = keys
	}
	keys[key] = struct{}{}
}

// jitteredTTL spreads expiry by up to -25% of ttl. Entries stored in the same
// second (an API restart makes every agent reconnect at once) would otherwise
// all expire together and send every agent back through bcrypt in the same
// instant, which on a small host queues behind the CPU for seconds.
func (c *cachedAgentAuth) jitteredTTL() time.Duration {
	return c.jitter(c.ttl)
}

func jitterTTL(ttl time.Duration) time.Duration {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ttl // no jitter beats failing an authentication
	}
	return ttl - time.Duration(binary.BigEndian.Uint64(b[:])%uint64(int64(ttl)/4+1))
}

// purgeExpiredLocked drops aged-out entries. Caller must hold the write lock.
func (c *cachedAgentAuth) purgeExpiredLocked(now time.Time) {
	for key, entry := range c.entries {
		if !now.Before(entry.expiresAt) {
			c.deleteEntryLocked(key, entry.agent.ID)
		}
	}
}

// deleteEntryLocked removes one entry and its byAgent back-reference.
// Caller must hold the write lock.
func (c *cachedAgentAuth) deleteEntryLocked(key [sha256.Size]byte, agentID uuid.UUID) {
	delete(c.entries, key)
	if keys, ok := c.byAgent[agentID]; ok {
		delete(keys, key)
		if len(keys) == 0 {
			delete(c.byAgent, agentID)
		}
	}
}

// InvalidateAgent drops every cached verification belonging to agentID.
func (c *cachedAgentAuth) InvalidateAgent(agentID uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.byAgent[agentID] {
		delete(c.entries, key)
	}
	delete(c.byAgent, agentID)
}

// RotateAPIKey invalidates the agent's cached verifications before returning.
//
// This is the half of the TTL trade that must not be left to the clock: an
// operator who rotates a key because it leaked expects the old key to stop
// working now, not within a minute.
func (c *cachedAgentAuth) RotateAPIKey(ctx context.Context, agentID uuid.UUID) (string, error) {
	rawKey, err := c.AgentService.RotateAPIKey(ctx, agentID)
	// Invalidate on the error path too: a rotation that failed after the row was
	// written would otherwise leave this process serving the superseded key.
	c.InvalidateAgent(agentID)
	return rawKey, err
}

// Delete invalidates the agent's cached verifications before returning, so a
// deleted agent's key stops authenticating immediately.
func (c *cachedAgentAuth) Delete(ctx context.Context, id uuid.UUID) error {
	err := c.AgentService.Delete(ctx, id)
	c.InvalidateAgent(id)
	return err
}

// SetAgentActivityLogRepo forwards the optional dependency to the wrapped
// service, so that wrapping does not break the AgentServiceConfigurable type
// assertion done at wiring time in cmd/api. Without this, the wrapper would
// fail the assertion and the activity log would silently stop being written.
func (c *cachedAgentAuth) SetAgentActivityLogRepo(repo repository.AgentActivityLogRepository) {
	if configurable, ok := c.AgentService.(AgentServiceConfigurable); ok {
		configurable.SetAgentActivityLogRepo(repo)
	}
}

// SetCheckoutHeartbeatExtender forwards the optional dependency, same reason
// as SetAgentActivityLogRepo above.
func (c *cachedAgentAuth) SetCheckoutHeartbeatExtender(ext CheckoutHeartbeatExtender) {
	if configurable, ok := c.AgentService.(AgentServiceConfigurable); ok {
		configurable.SetCheckoutHeartbeatExtender(ext)
	}
}

// SetAgentWorkspaceGrantRepo forwards the optional dependency, same reason as
// SetAgentActivityLogRepo above. Without this forward, wiring the repo in
// cmd/api would silently no-op against the cache wrapper instead of reaching
// the wrapped *agentService, and Authenticate would keep using the legacy
// path forever.
func (c *cachedAgentAuth) SetAgentWorkspaceGrantRepo(repo repository.AgentWorkspaceGrantRepository) {
	if configurable, ok := c.AgentService.(AgentServiceConfigurable); ok {
		configurable.SetAgentWorkspaceGrantRepo(repo)
	}
}

// SetAgentAPIKeyRepo forwards the optional dependency, same reason as
// SetAgentWorkspaceGrantRepo above.
func (c *cachedAgentAuth) SetAgentAPIKeyRepo(repo repository.AgentAPIKeyRepository) {
	if configurable, ok := c.AgentService.(AgentAPIKeyConfigurable); ok {
		configurable.SetAgentAPIKeyRepo(repo)
	}
}

// AgentSponsorConfigurable is implemented by the agent service and its cache
// wrapper; the wiring code asserts on it to hand over the sponsor recorder.
type AgentSponsorConfigurable interface {
	SetAgentSponsorRecorder(AgentSponsorRecorder)
}

// SetAgentSponsorRecorder forwards the optional dependency, same reason as
// SetAgentWorkspaceGrantRepo above: without the forward the wiring in cmd/api
// asserts on the wrapper, succeeds, and records nothing.
func (c *cachedAgentAuth) SetAgentSponsorRecorder(r AgentSponsorRecorder) {
	if configurable, ok := c.AgentService.(AgentSponsorConfigurable); ok {
		configurable.SetAgentSponsorRecorder(r)
	}
}

// SetQuotaService forwards optional quota enforcement to the wrapped AgentService.
func (c *cachedAgentAuth) SetQuotaService(q QuotaService) {
	if configurable, ok := c.AgentService.(interface{ SetQuotaService(QuotaService) }); ok {
		configurable.SetQuotaService(q)
	}
}

var (
	_ AgentSponsorConfigurable = (*cachedAgentAuth)(nil)
	_ AgentSponsorConfigurable = (*agentService)(nil)
	_ AgentSponsorConfigurable = (*agentKeyService)(nil)
)

// Compile-time proof that the wrapper still satisfies the optional-dependency
// interface the wiring code asserts on.
var _ AgentServiceConfigurable = (*cachedAgentAuth)(nil)
