package gobreaker

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNoSharedStore is returned when there is no shared store.
	ErrNoSharedStore = errors.New("no shared store")
	// ErrNoSharedState is returned when there is no shared state.
	ErrNoSharedState = errors.New("no shared state")
)

// SharedState represents the shared state of DistributedCircuitBreaker.
type SharedState struct {
	State      State     `json:"state"`
	Generation uint64    `json:"generation"`
	Age        uint64    `json:"age"`
	Counts     Counts    `json:"counts"`
	Buckets    []Counts  `json:"buckets"`
	Start      time.Time `json:"start"`
	Expiry     time.Time `json:"expiry"`
}

// SharedDataStore stores the shared state of DistributedCircuitBreaker.
type SharedDataStore interface {
	Lock(name string) error
	Unlock(name string) error
	GetData(name string) ([]byte, error)
	SetData(name string, data []byte) error
}

// DistributedCircuitBreaker extends CircuitBreaker with SharedDataStore.
type DistributedCircuitBreaker[T any] struct {
	*CircuitBreaker[T]
	store SharedDataStore
}

// NewDistributedCircuitBreaker returns a new DistributedCircuitBreaker.
func NewDistributedCircuitBreaker[T any](store SharedDataStore, settings Settings) (dcb *DistributedCircuitBreaker[T], err error) {
	if store == nil {
		return nil, ErrNoSharedStore
	}

	dcb = &DistributedCircuitBreaker[T]{
		CircuitBreaker: NewCircuitBreaker[T](settings),
		store:          store,
	}

	err = dcb.lock()
	if err != nil {
		return nil, err
	}
	defer func() {
		e := dcb.unlock()
		if err == nil {
			err = e
		}
	}()

	_, err = dcb.getSharedState()
	if err == ErrNoSharedState {
		err = dcb.setSharedState(dcb.extract())
	}
	if err != nil {
		return nil, err
	}

	return dcb, nil
}

const (
	mutexTimeout  = 5 * time.Second
	mutexWaitTime = 500 * time.Millisecond
)

func (dcb *DistributedCircuitBreaker[T]) mutexKey() string {
	return "gobreaker:mutex:" + dcb.name
}

func (dcb *DistributedCircuitBreaker[T]) lock() error {
	if dcb.store == nil {
		return ErrNoSharedStore
	}

	var err error
	expiry := time.Now().Add(mutexTimeout)
	for time.Now().Before(expiry) {
		err = dcb.store.Lock(dcb.mutexKey())
		if err == nil {
			return nil
		}

		time.Sleep(mutexWaitTime)
	}
	return err
}

func (dcb *DistributedCircuitBreaker[T]) unlock() error {
	if dcb.store == nil {
		return ErrNoSharedStore
	}

	return dcb.store.Unlock(dcb.mutexKey())
}

func (dcb *DistributedCircuitBreaker[T]) sharedStateKey() string {
	return "gobreaker:state:" + dcb.name
}

func (dcb *DistributedCircuitBreaker[T]) getSharedState() (SharedState, error) {
	var state SharedState
	if dcb.store == nil {
		return state, ErrNoSharedStore
	}

	data, err := dcb.store.GetData(dcb.sharedStateKey())
	if len(data) == 0 {
		return state, ErrNoSharedState
	} else if err != nil {
		return state, err
	}

	err = json.Unmarshal(data, &state)
	return state, err
}

func (dcb *DistributedCircuitBreaker[T]) setSharedState(state SharedState) error {
	if dcb.store == nil {
		return ErrNoSharedStore
	}

	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	return dcb.store.SetData(dcb.sharedStateKey(), data)
}

func (dcb *DistributedCircuitBreaker[T]) inject(shared SharedState) {
	dcb.mutex.Lock()
	defer dcb.mutex.Unlock()

	dcb.state = shared.State
	dcb.generation = shared.Generation
	dcb.counts.Counts = shared.Counts
	dcb.counts.age = shared.Age
	dcb.counts.buckets = copyBuckets(shared.Buckets)
	dcb.start = shared.Start
	dcb.expiry = shared.Expiry
}

func copyBuckets(buckets []Counts) []Counts {
	if buckets == nil {
		return []Counts{}
	}

	counts := make([]Counts, len(buckets))
	copy(counts, buckets)
	return counts
}

func (dcb *DistributedCircuitBreaker[T]) extract() SharedState {
	dcb.mutex.Lock()
	defer dcb.mutex.Unlock()

	state := SharedState{
		State:      dcb.state,
		Generation: dcb.generation,
		Age:        dcb.counts.age,
		Counts:     dcb.counts.Counts,
		Buckets:    copyBuckets(dcb.counts.buckets),
		Start:      dcb.start,
		Expiry:     dcb.expiry,
	}

	return state
}

// update runs f on the shared state while holding the lock of the store.
func (dcb *DistributedCircuitBreaker[T]) update(f func()) (err error) {
	err = dcb.lock()
	if err != nil {
		return err
	}
	defer func() {
		e := dcb.unlock()
		if err == nil {
			err = e
		}
	}()

	shared, err := dcb.getSharedState()
	if err != nil {
		return err
	}

	dcb.inject(shared)
	f()
	return dcb.setSharedState(dcb.extract())
}

// State returns the State of DistributedCircuitBreaker.
func (dcb *DistributedCircuitBreaker[T]) State() (state State, err error) {
	err = dcb.update(func() {
		state = dcb.CircuitBreaker.State()
	})
	return state, err
}

// Execute runs the given request if the DistributedCircuitBreaker accepts it.
// The lock of the store is not held while the request runs.
// If the request succeeds but its result cannot be stored, Execute returns
// the result of the request together with the error of the store.
// If a panic occurs in the request, the DistributedCircuitBreaker handles it
// as an error and causes the same panic again.
func (dcb *DistributedCircuitBreaker[T]) Execute(req func() (T, error)) (t T, err error) {
	var generation, age uint64
	var rejected error
	err = dcb.update(func() {
		dcb.releaseLostRequests()
		generation, age, rejected = dcb.beforeRequest()
	})
	if rejected != nil {
		return t, rejected
	}
	if err != nil {
		return t, err
	}

	defer func() {
		if e := recover(); e != nil {
			_ = dcb.update(func() {
				dcb.afterRequest(generation, age, fmt.Errorf("%v", e))
			})
			panic(e)
		}
	}()

	t, err = req()
	e := dcb.update(func() {
		dcb.afterRequest(generation, age, err)
	})
	if err == nil {
		err = e
	}
	return t, err
}

// releaseLostRequests makes room for new requests in the half-open state if no
// request has started for the timeout. The process running a request can die
// without reporting its result, which would keep the breaker half-open for ever.
func (dcb *DistributedCircuitBreaker[T]) releaseLostRequests() {
	dcb.mutex.Lock()
	defer dcb.mutex.Unlock()

	now := time.Now()
	state, _, _ := dcb.currentState(now)
	if state != StateHalfOpen {
		return
	}

	if dcb.counts.validRequests() < dcb.maxRequests {
		// The time counts from the last request that was let in.
		dcb.start = now
	} else if now.Sub(dcb.start) > dcb.timeout {
		dcb.toNewGeneration(now)
	}
}
