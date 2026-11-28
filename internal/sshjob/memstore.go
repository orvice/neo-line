package sshjob

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MemoryStore is an in-process [Store]. It is intended for tests and
// single-process experiments; several [Manager] instances can share one
// MemoryStore to emulate a multi-replica deployment.
type MemoryStore struct {
	mu      sync.Mutex
	jobs    map[string]*memJob
	active  map[string]map[string]struct{} // server -> job ids
	order   []string                       // creation order (oldest first)
	subs    map[string]map[chan struct{}]struct{}
	failing error
}

type memJob struct {
	meta    Meta
	entries []Entry
	seq     uint64
	wake    chan struct{} // closed and replaced on every append / finish
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		jobs:   map[string]*memJob{},
		active: map[string]map[string]struct{}{},
		subs:   map[string]map[chan struct{}]struct{}{},
	}
}

// SetFailure makes every subsequent call fail with err (nil restores normal
// behaviour). It simulates a store outage.
func (s *MemoryStore) SetFailure(err error) {
	s.mu.Lock()
	s.failing = err
	s.mu.Unlock()
}

// Expire drops a job record and its output, as a TTL would.
func (s *MemoryStore) Expire(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, jobID)
}

func (s *MemoryStore) check() error {
	if s.failing != nil {
		return s.failing
	}
	return nil
}

func (s *MemoryStore) Create(_ context.Context, meta Meta, maxActive int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	if len(s.active[meta.ServerID]) >= maxActive {
		return ErrTooManyJobs
	}
	meta.Status = StatusRunning
	s.jobs[meta.JobID] = &memJob{meta: meta, wake: make(chan struct{})}
	if s.active[meta.ServerID] == nil {
		s.active[meta.ServerID] = map[string]struct{}{}
	}
	s.active[meta.ServerID][meta.JobID] = struct{}{}
	s.order = append(s.order, meta.JobID)
	return nil
}

func (s *MemoryStore) GetMeta(_ context.Context, jobID string) (Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return Meta{}, err
	}
	j, ok := s.jobs[jobID]
	if !ok {
		return Meta{}, ErrNotFound
	}
	return j.meta, nil
}

func (j *memJob) append(stream string, data []byte) {
	j.seq++
	j.entries = append(j.entries, Entry{ID: fmt.Sprintf("%d-0", j.seq), Stream: stream, Data: append([]byte(nil), data...)})
	close(j.wake)
	j.wake = make(chan struct{})
}

func (s *MemoryStore) AppendOutput(_ context.Context, jobID, stream string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	j, ok := s.jobs[jobID]
	if !ok {
		return ErrNotFound
	}
	j.append(stream, data)
	return nil
}

func (s *MemoryStore) ReadOutput(ctx context.Context, jobID, cursor string, limit int, wait time.Duration) ([]Entry, bool, error) {
	if limit <= 0 {
		limit = 1
	}
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	for {
		s.mu.Lock()
		if err := s.check(); err != nil {
			s.mu.Unlock()
			return nil, false, err
		}
		j, ok := s.jobs[jobID]
		if !ok {
			s.mu.Unlock()
			return nil, false, ErrNotFound
		}
		var out []Entry
		more := false
		for _, e := range j.entries {
			if cursor != "" && compareIDs(e.ID, cursor) <= 0 {
				continue
			}
			if len(out) == limit {
				more = true
				break
			}
			out = append(out, Entry{ID: e.ID, Stream: e.Stream, Data: append([]byte(nil), e.Data...)})
		}
		wake := j.wake
		s.mu.Unlock()
		if len(out) > 0 || timer == nil {
			return out, more, nil
		}
		select {
		case <-wake:
		case <-timer:
			return nil, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (s *MemoryStore) Finish(_ context.Context, jobID string, final Final) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return false, err
	}
	j, ok := s.jobs[jobID]
	if !ok || j.meta.Status != StatusRunning {
		return false, nil
	}
	j.meta.Status = final.Status
	j.meta.ExitCode = final.ExitCode
	j.meta.Error = final.Error
	j.meta.FinishedAt = final.FinishedAt
	j.meta.StdoutBytes = final.StdoutBytes
	j.meta.StderrBytes = final.StderrBytes
	j.meta.Truncated = final.Truncated
	delete(s.active[j.meta.ServerID], jobID)
	j.append(StreamControl, []byte("done"))
	return true, nil
}

func (s *MemoryStore) Heartbeat(_ context.Context, jobID string, at time.Time, c Counters) (HeartbeatState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return HeartbeatOK, err
	}
	j, ok := s.jobs[jobID]
	if !ok || j.meta.Status != StatusRunning {
		return HeartbeatGone, nil
	}
	j.meta.HeartbeatAt = at
	j.meta.StdoutBytes = c.StdoutBytes
	j.meta.StderrBytes = c.StderrBytes
	j.meta.Truncated = c.Truncated
	if j.meta.CancelRequested {
		return HeartbeatCancel, nil
	}
	return HeartbeatOK, nil
}

func (s *MemoryStore) RequestCancel(_ context.Context, jobID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return false, err
	}
	j, ok := s.jobs[jobID]
	if !ok {
		return false, nil
	}
	if j.meta.Status == StatusRunning {
		j.meta.CancelRequested = true
	}
	for ch := range s.subs[jobID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return true, nil
}

func (s *MemoryStore) SubscribeCancel(_ context.Context, jobID string) (<-chan struct{}, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return nil, nil, err
	}
	ch := make(chan struct{}, 1)
	if s.subs[jobID] == nil {
		s.subs[jobID] = map[chan struct{}]struct{}{}
	}
	s.subs[jobID][ch] = struct{}{}
	return ch, func() {
		s.mu.Lock()
		delete(s.subs[jobID], ch)
		s.mu.Unlock()
	}, nil
}

func (s *MemoryStore) ActiveJobs(_ context.Context, serverID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(s.active[serverID]))
	for id := range s.active[serverID] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *MemoryStore) ReleaseActive(_ context.Context, serverID, jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return err
	}
	delete(s.active[serverID], jobID)
	return nil
}

func (s *MemoryStore) ListIDs(_ context.Context, serverID string, offset, count int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(); err != nil {
		return nil, err
	}
	var live []string
	for _, id := range s.order {
		j, ok := s.jobs[id]
		if !ok {
			continue
		}
		if serverID != "" && j.meta.ServerID != serverID {
			continue
		}
		live = append(live, id)
	}
	// Newest first.
	for i, k := 0, len(live)-1; i < k; i, k = i+1, k-1 {
		live[i], live[k] = live[k], live[i]
	}
	if offset >= len(live) {
		return nil, nil
	}
	live = live[offset:]
	if count < len(live) {
		live = live[:count]
	}
	return live, nil
}
