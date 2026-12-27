package gobreaker

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// leaseServer is the part of a store that all processes share. Its lock can
// expire while it is held, like a lock in Redis.
type leaseServer struct {
	mu     sync.Mutex
	data   map[string][]byte
	holder *leaseStore
}

func newLeaseServer() *leaseServer {
	return &leaseServer{data: make(map[string][]byte)}
}

func (s *leaseServer) expireLock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holder = nil
}

func (s *leaseServer) held() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holder != nil
}

// leaseStore is the store of one process.
type leaseStore struct {
	server *leaseServer
	setErr error
	onLock func() // runs once, just before the lock is taken
}

func (s *leaseStore) Lock(string) error {
	if f := s.onLock; f != nil {
		s.onLock = nil
		f()
	}
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	if s.server.holder != nil {
		return errors.New("lock is taken")
	}
	s.server.holder = s
	return nil
}

func (s *leaseStore) Unlock(string) error {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	if s.server.holder != s {
		return errors.New("unlock failed")
	}
	s.server.holder = nil
	return nil
}

func (s *leaseStore) GetData(name string) ([]byte, error) {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	return s.server.data[name], nil
}

func (s *leaseStore) SetData(name string, data []byte) error {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	if s.setErr != nil {
		return s.setErr
	}
	s.server.data[name] = data
	return nil
}

func newLeaseBreaker(t *testing.T, server *leaseServer) *DistributedCircuitBreaker[any] {
	t.Helper()
	dcb, err := NewDistributedCircuitBreaker[any](&leaseStore{server: server}, Settings{
		Name:        "lease",
		Timeout:     time.Minute,
		ReadyToTrip: func(counts Counts) bool { return counts.ConsecutiveFailures >= 3 },
	})
	if err != nil {
		t.Fatal(err)
	}
	return dcb
}

// moveBack makes the shared state look as if the given time had passed.
func moveBack(t *testing.T, server *leaseServer, period time.Duration) {
	t.Helper()
	const key = "gobreaker:state:lease"
	var state SharedState
	server.mu.Lock()
	defer server.mu.Unlock()
	assert.NoError(t, json.Unmarshal(server.data[key], &state))
	state.Start = state.Start.Add(-period)
	if !state.Expiry.IsZero() {
		state.Expiry = state.Expiry.Add(-period)
	}
	data, err := json.Marshal(state)
	assert.NoError(t, err)
	server.data[key] = data
}

func openBreaker(t *testing.T, dcb *DistributedCircuitBreaker[any]) {
	t.Helper()
	for range 3 {
		assert.NoError(t, failRequest(dcb))
	}
	assertState(t, dcb, StateOpen)
}

func TestDistributedRequestOutlivesLock(t *testing.T) {
	server := newLeaseServer()
	dcb := newLeaseBreaker(t, server)

	result, err := dcb.Execute(func() (any, error) {
		server.expireLock()
		return "ok", nil
	})
	assert.NoError(t, err)
	assert.Equal(t, "ok", result)
}

func TestDistributedRequestDoesNotHoldLock(t *testing.T) {
	server := newLeaseServer()
	slow, other := newLeaseBreaker(t, server), newLeaseBreaker(t, server)

	_, err := slow.Execute(func() (any, error) {
		assert.False(t, server.held())
		server.expireLock() // lets the test go on if the lock is held
		return nil, successRequest(other)
	})
	assert.NoError(t, err)

	state, err := slow.getSharedState()
	assert.NoError(t, err)
	assert.Equal(t, Counts{Requests: 2, TotalSuccesses: 2, ConsecutiveSuccesses: 2}, state.Counts)
}

func TestDistributedSlowRequestKeepsBreakerOpen(t *testing.T) {
	server := newLeaseServer()
	slow, other := newLeaseBreaker(t, server), newLeaseBreaker(t, server)

	_, _ = slow.Execute(func() (any, error) {
		server.expireLock()
		openBreaker(t, other)
		return "ok", nil
	})
	assertState(t, other, StateOpen)
}

func TestDistributedPanicIsRecorded(t *testing.T) {
	server := newLeaseServer()
	dcb := newLeaseBreaker(t, server)

	assert.PanicsWithValue(t, "oops", func() {
		_, _ = dcb.Execute(func() (any, error) { panic("oops") })
	})
	state, err := dcb.getSharedState()
	assert.NoError(t, err)
	assert.Equal(t, uint32(1), state.Counts.TotalFailures)
	assert.False(t, server.held())
}

// A half-open breaker lets a limited number of requests in. A process that
// dies during such a request never reports the result.
func TestDistributedHalfOpenRecoversFromLostRequest(t *testing.T) {
	server := newLeaseServer()
	dead, other := newLeaseBreaker(t, server), newLeaseBreaker(t, server)
	openBreaker(t, other)
	moveBack(t, server, time.Minute+time.Second)

	_, _ = dead.Execute(func() (any, error) {
		server.expireLock()
		assert.Equal(t, ErrTooManyRequests, successRequest(other), "the only place is taken")

		moveBack(t, server, time.Minute+time.Second)
		assert.NoError(t, successRequest(other), "the lost request must give up its place")
		assertState(t, other, StateClosed)
		return nil, errors.New("too late")
	})
	state, err := other.getSharedState()
	assert.NoError(t, err)
	assert.Equal(t, StateClosed, state.State)
	assert.Equal(t, Counts{}, state.Counts, "a late result must not count")
}

func TestDistributedHalfOpenCountsFromLastRequest(t *testing.T) {
	server := newLeaseServer()
	slow, other := newLeaseBreaker(t, server), newLeaseBreaker(t, server)
	openBreaker(t, other)
	moveBack(t, server, time.Minute+time.Second)
	assertState(t, other, StateHalfOpen)
	moveBack(t, server, time.Hour) // nobody sends a request for a long time

	_, _ = slow.Execute(func() (any, error) {
		server.expireLock()
		assert.Equal(t, ErrTooManyRequests, successRequest(other), "the request has only just started")
		return nil, nil
	})
	assertState(t, other, StateClosed)
}

func TestDistributedStoreErrorAfterRequest(t *testing.T) {
	server := newLeaseServer()
	dcb := newLeaseBreaker(t, server)
	store := dcb.store.(*leaseStore)
	errStore, errRequest := errors.New("store is down"), errors.New("request failed")

	for _, tt := range []struct{ request, want error }{{nil, errStore}, {errRequest, errRequest}} {
		store.setErr = nil
		result, err := dcb.Execute(func() (any, error) {
			store.setErr = errStore
			return "result", tt.request
		})
		assert.Equal(t, "result", result)
		assert.Equal(t, tt.want, err)
	}
}

func TestDistributedStoreErrorBeforeRequest(t *testing.T) {
	dcb := newLeaseBreaker(t, newLeaseServer())
	errStore := errors.New("store is down")
	dcb.store.(*leaseStore).setErr = errStore

	_, err := dcb.Execute(func() (any, error) {
		t.Error("the request must not run")
		return nil, nil
	})
	assert.Equal(t, errStore, err)
}

func TestDistributedStateIsReadUnderLock(t *testing.T) {
	server := newLeaseServer()
	dcb, other := newLeaseBreaker(t, server), newLeaseBreaker(t, server)
	store := dcb.store.(*leaseStore)
	fail := func() { assert.NoError(t, failRequest(other)) }

	store.onLock = fail
	assert.NoError(t, failRequest(dcb))
	store.onLock = fail
	assertState(t, dcb, StateOpen)
}
