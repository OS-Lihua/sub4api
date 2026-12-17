package service

import (
	"strings"
	"sync"
	"time"
)

const (
	// openAIModelTransientStreakTTL bounds how long an API-key failure streak survives
	// without a new failure. It exists only so the map does not keep state for
	// account+model pairs that stopped being used; a streak is otherwise reset
	// by recordSuccess alone.
	//
	// It must stay well above the cooldowns. Resetting the streak on a short
	// wall-clock window makes the breaker's sensitivity depend on request rate:
	// a gateway called less often than the window never reaches streak 2, so a
	// broken upstream is never cooled down and every request pays a failed
	// attempt plus a failover before reaching a healthy account. Low-traffic
	// deployments were hit hardest, which is the opposite of what a breaker
	// should do.
	openAIModelTransientStreakTTL     = 30 * time.Minute
	openAIModelTransientShortCooldown = 10 * time.Second
	openAIModelTransientLongCooldown  = 45 * time.Second
	openAIModelTransientDefaultMax    = 4096
	openAIModelTransientMaxModelBytes = 512

	openAICodexCapacityWindow       = 10 * time.Second
	openAICodexCapacityCooldown     = 30 * time.Second
	openAICodexCapacityMaxCooldown  = 2 * time.Minute
	openAICodexCapacityProbeTimeout = 2 * time.Minute
)

type openAIAccountModelKey struct {
	AccountID int64
	Model     string
}

type openAIAccountModelTransientEntry struct {
	failureStreak int
	lastFailure   time.Time
	blockUntil    time.Time
	lastTouched   time.Time
	capacity      bool
	probe         *openAICodexCapacityProbe
}

// A probe is unique to one selected attempt. A late success from before the
// cooldown (or from an expired probe) must not clear a newer block.
type openAICodexCapacityProbe struct {
	until time.Time
}

type openAIAccountModelTransientDecision struct {
	FailureStreak int
	Cooldown      time.Duration
	BlockUntil    time.Time
}

type openAIAccountModelTransientState struct {
	mu         sync.Mutex
	entries    map[openAIAccountModelKey]openAIAccountModelTransientEntry
	maxEntries int
}

func newOpenAIAccountModelTransientState(maxEntries int) *openAIAccountModelTransientState {
	if maxEntries <= 0 {
		maxEntries = openAIModelTransientDefaultMax
	}
	return &openAIAccountModelTransientState{
		entries:    make(map[openAIAccountModelKey]openAIAccountModelTransientEntry),
		maxEntries: maxEntries,
	}
}

func normalizeOpenAIAccountModelTransientModel(model string) string {
	model = strings.TrimSpace(model)
	if len(model) > openAIModelTransientMaxModelBytes {
		return ""
	}
	return strings.ToLower(model)
}

func openAIAccountModelTransientKey(accountID int64, model string) (openAIAccountModelKey, bool) {
	model = normalizeOpenAIAccountModelTransientModel(model)
	if accountID <= 0 || model == "" {
		return openAIAccountModelKey{}, false
	}
	return openAIAccountModelKey{AccountID: accountID, Model: model}, true
}

func (s *openAIAccountModelTransientState) recordFailure(accountID int64, model string, now time.Time) openAIAccountModelTransientDecision {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return openAIAccountModelTransientDecision{}
	}
	if now.IsZero() {
		now = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[openAIAccountModelKey]openAIAccountModelTransientEntry)
	}
	entry, exists := s.entries[key]
	if !exists {
		s.evictOldestLocked()
	}
	// The streak is cleared by recordSuccess. Only drop it here when the entry
	// is stale beyond the TTL, or when the clock moved backwards.
	if !exists || entry.capacity || entry.lastFailure.IsZero() || now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL || now.Before(entry.lastFailure) {
		entry = openAIAccountModelTransientEntry{}
	}
	entry.failureStreak++
	entry.lastFailure = now
	entry.lastTouched = now

	cooldown := time.Duration(0)
	switch {
	case entry.failureStreak >= 3:
		cooldown = openAIModelTransientLongCooldown
	case entry.failureStreak == 2:
		cooldown = openAIModelTransientShortCooldown
	}
	if cooldown > 0 {
		entry.blockUntil = now.Add(cooldown)
	} else {
		entry.blockUntil = time.Time{}
	}
	s.entries[key] = entry
	return openAIAccountModelTransientDecision{
		FailureStreak: entry.failureStreak,
		Cooldown:      cooldown,
		BlockUntil:    entry.blockUntil,
	}
}

// Two rejected turns in a short burst open the breaker. Concurrent in-flight
// rejections do not extend it. Only a rejected half-open probe escalates it.
func (s *openAIAccountModelTransientState) recordCapacityFailure(account *Account, model string, now time.Time) openAIAccountModelTransientDecision {
	if s == nil || account == nil {
		return openAIAccountModelTransientDecision{}
	}
	key, ok := openAIAccountModelTransientKey(account.ID, model)
	if !ok {
		return openAIAccountModelTransientDecision{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[openAIAccountModelKey]openAIAccountModelTransientEntry)
	}
	entry, exists := s.entries[key]
	if !exists {
		s.evictOldestLocked()
	}
	if !entry.capacity || now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL ||
		(entry.failureStreak == 1 && now.Sub(entry.lastFailure) > openAICodexCapacityWindow) {
		entry = openAIAccountModelTransientEntry{capacity: true}
	}
	if entry.failureStreak >= 2 && (now.Before(entry.blockUntil) ||
		entry.probe == nil || entry.probe != account.openAICapacityProbe) {
		return openAIAccountModelTransientDecision{}
	}
	entry.probe = nil
	entry.failureStreak++
	entry.lastFailure, entry.lastTouched = now, now
	var cooldown time.Duration
	switch {
	case entry.failureStreak == 2:
		cooldown = openAICodexCapacityCooldown
	case entry.failureStreak == 3:
		cooldown = 2 * openAICodexCapacityCooldown
	case entry.failureStreak >= 4:
		cooldown = openAICodexCapacityMaxCooldown
	}
	if cooldown > 0 {
		entry.blockUntil = now.Add(cooldown)
	}
	s.entries[key] = entry
	return openAIAccountModelTransientDecision{FailureStreak: entry.failureStreak, Cooldown: cooldown, BlockUntil: entry.blockUntil}
}

// Reserve a half-open probe only after selection, so scanning or rechecking
// candidates cannot consume it.
func (s *openAIAccountModelTransientState) tryCapacityProbe(accountID int64, model string, now time.Time) (*openAICodexCapacityProbe, bool) {
	key, valid := openAIAccountModelTransientKey(accountID, model)
	if !valid {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	if !entry.capacity || entry.blockUntil.IsZero() || now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL {
		return nil, true
	}
	if now.Before(entry.blockUntil) || (entry.probe != nil && now.Before(entry.probe.until)) {
		return nil, false
	}
	entry.probe = &openAICodexCapacityProbe{until: now.Add(openAICodexCapacityProbeTimeout)}
	entry.lastTouched = now
	s.entries[key] = entry
	return entry.probe, true
}

func (s *openAIAccountModelTransientState) recordSuccess(accountID int64, model string) {
	s.recordResult(accountID, model, nil, true)
}

func (s *openAIAccountModelTransientState) recordResult(accountID int64, model string, probe *openAICodexCapacityProbe, success bool) {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	if entry.capacity && (probe == nil || entry.probe != probe) {
		return
	}
	if success {
		delete(s.entries, key)
	} else if entry.capacity {
		// A non-capacity error is inconclusive. Allow the next probe.
		entry.probe = nil
		s.entries[key] = entry
	}
}

func (s *openAIAccountModelTransientState) isBlocked(accountID int64, model string, now time.Time) bool {
	key, ok := openAIAccountModelTransientKey(accountID, model)
	if s == nil || !ok {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.entries[key]
	if !exists {
		return false
	}
	if !entry.lastFailure.IsZero() && now.Sub(entry.lastFailure) > openAIModelTransientStreakTTL {
		delete(s.entries, key)
		return false
	}
	entry.lastTouched = now
	s.entries[key] = entry
	return now.Before(entry.blockUntil) || (entry.probe != nil && now.Before(entry.probe.until))
}

func (s *openAIAccountModelTransientState) size() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *openAIAccountModelTransientState) evictOldestLocked() {
	if s.maxEntries <= 0 {
		s.maxEntries = openAIModelTransientDefaultMax
	}
	if len(s.entries) < s.maxEntries {
		return
	}
	var oldestKey openAIAccountModelKey
	var oldestTime time.Time
	found := false
	for key, entry := range s.entries {
		if !found || entry.lastTouched.Before(oldestTime) {
			oldestKey = key
			oldestTime = entry.lastTouched
			found = true
		}
	}
	if found {
		delete(s.entries, oldestKey)
	}
}
