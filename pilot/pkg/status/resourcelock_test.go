// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package status

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/test"
	"istio.io/istio/pkg/util/sets"
)

// TestLockLoop is a regression test for an issue that cause infinite loops in the worker handler
func TestLockLoop(t *testing.T) {
	mgr := NewManager(nil)
	g := make(chan struct{}, 10)
	fakefunc := func(status Manipulator, context any) {
	}
	allowWork := make(chan struct{})
	c1 := mgr.CreateIstioStatusController(fakefunc)
	wp := NewWorkerPool(func(c *config.Config) {
		g <- struct{}{}
		<-allowWork
	}, func(resource Resource) *config.Config {
		return &config.Config{
			Meta: config.Meta{Generation: 11},
		}
	}, 10)
	go wp.Run(test.NewContext(t))

	r1 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "11",
	}
	r2 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r2",
			Version: "r2",
		},
		Namespace:  "r2",
		Name:       "r2",
		Generation: "12",
	}
	// Add a resource that takes a while
	wp.Push(r1, c1, nil)
	// Once it is in progress, and another resource
	<-g
	wp.Push(r2, c1, nil)
	// Now add the first resource again. This should be queued up
	wp.Push(r1, c1, nil)
	// In the issue we are regression testing, the time between now and closing AllowWork would infinite loop
	// Unfortunately, we don't really have a way to assert this is not infinite looping beyond looking at the logs manually..
	time.Sleep(time.Millisecond)
	// And should complete once we unblock the work
	close(allowWork)
	<-g
}

func TestResourceLock_Lock(t *testing.T) {
	g := NewGomegaWithT(t)
	r1 := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "11",
	}
	r1a := Resource{
		GroupVersionResource: schema.GroupVersionResource{
			Group:   "r1",
			Version: "r1",
		},
		Namespace:  "r1",
		Name:       "r1",
		Generation: "12",
	}
	var runCount int32
	x := make(chan struct{})
	y := make(chan struct{})
	mgr := NewManager(nil)
	fakefunc := func(status Manipulator, context any) {
		x <- struct{}{}
		atomic.AddInt32(&runCount, 1)
		y <- struct{}{}
	}
	c1 := mgr.CreateIstioStatusController(fakefunc)
	c2 := mgr.CreateIstioStatusController(fakefunc)
	workers := NewWorkerPool(func(_ *config.Config) {
	}, func(resource Resource) *config.Config {
		// The live object is at whatever generation was last observed and pushed.
		gen, _ := strconv.ParseInt(resource.Generation, 10, 64)
		return &config.Config{
			Meta: config.Meta{Generation: gen},
		}
	}, 10)
	ctx, cancel := context.WithCancel(context.Background())
	workers.Run(ctx)
	workers.Push(r1, c1, nil)
	workers.Push(r1, c2, nil)
	workers.Push(r1, c1, nil)
	<-x
	<-y
	<-x
	workers.Push(r1, c1, nil)
	workers.Push(r1a, c1, nil)
	<-y
	<-x
	select {
	case <-x:
		t.FailNow()
	default:
	}
	<-y
	result := atomic.LoadInt32(&runCount)
	g.Expect(result).To(Equal(int32(3)))
	cancel()
}

// TestWorkQueuePushUpdatesGeneration is a regression test for status updates being silently dropped.
// A second Push for an object that is still queued must carry the newer generation forward, otherwise
// the worker sees a generation mismatch against the live object and drops the write without retrying.
func TestWorkQueuePushUpdatesGeneration(t *testing.T) {
	g := NewWithT(t)
	wq := WorkQueue{cache: map[lockResource]cacheEntry{}}
	ctl := &Controller{}
	res := Resource{
		GroupVersionResource: schema.GroupVersionResource{Group: "gateway.networking.k8s.io", Version: "v1", Resource: "backendtlspolicies"},
		Namespace:            "default",
		Name:                 "policy",
	}

	gen1 := res
	gen1.Generation = "1"
	wq.Push(gen1, ctl, "status for generation 1")

	// the object is updated before the worker gets to it
	gen2 := res
	gen2.Generation = "2"
	wq.Push(gen2, ctl, "status for generation 2")

	e := wq.Pop(sets.New[lockResource]())
	g.Expect(e.cacheResource.Generation).To(Equal("2"))
	g.Expect(e.perControllerStatus[ctl]).To(Equal("status for generation 2"))
}

// TestWorkerPoolRetriesWhenStoreIsBehind is a regression test for status updates being dropped when the store has not
// observed the resource yet, as nothing else pushes them again.
func TestWorkerPoolRetriesWhenStoreIsBehind(t *testing.T) {
	gen := func(g int64) *config.Config {
		return &config.Config{Meta: config.Meta{Generation: g}}
	}
	cases := []struct {
		name string
		// store returns the object for each lookup; the last one is repeated
		store     []*config.Config
		wantWrite bool
		wantGets  int32
	}{
		{"not found, then observed", []*config.Config{nil, gen(2)}, true, 2},
		{"older generation, then observed", []*config.Config{gen(1), gen(1), gen(2)}, true, 3},
		{"never observed", []*config.Config{nil}, false, maxStoreRetries + 1},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			written := make(chan *config.Config, 1)
			var gets atomic.Int32
			mgr := NewManager(nil)
			c := mgr.CreateIstioStatusController(func(status Manipulator, context any) {})
			wp := NewWorkerPool(func(c *config.Config) {
				written <- c
			}, func(_ Resource) *config.Config {
				n := int(gets.Add(1))
				return tt.store[min(n, len(tt.store))-1]
			}, 10)
			wp.(*WorkerPool).retryDelay = func(int) time.Duration { return time.Millisecond }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wp.Run(ctx)

			wp.Push(Resource{
				GroupVersionResource: schema.GroupVersionResource{Group: "r1", Version: "r1"},
				Namespace:            "r1",
				Name:                 "r1",
				Generation:           "2",
			}, c, nil)

			if tt.wantWrite {
				g.Eventually(written).Should(Receive(HaveField("Generation", int64(2))))
			} else {
				g.Eventually(gets.Load).Should(Equal(tt.wantGets))
				g.Consistently(written, 100*time.Millisecond).ShouldNot(Receive())
			}
			g.Expect(gets.Load()).To(Equal(tt.wantGets))
		})
	}
}

// TestWorkQueueRequeue verifies a retried entry does not override status pushed since it was popped.
func TestWorkQueueRequeue(t *testing.T) {
	res := Resource{
		GroupVersionResource: schema.GroupVersionResource{Group: "r1", Version: "r1"},
		Namespace:            "r1",
		Name:                 "r1",
	}
	a, b := &Controller{}, &Controller{}
	writeNewer := func(wq *WorkQueue) {
		wq.Push(res, a, "a new")
		wq.Pop(sets.New[lockResource]())
		wq.Delete(res)
	}
	cases := []struct {
		name string
		// beforeRetry runs after the entry was popped, before it is scheduled for a retry
		beforeRetry func(wq *WorkQueue)
		// whileWaiting runs while the entry is waiting to be retried
		whileWaiting func(wq *WorkQueue)
		want         map[*Controller]any
	}{
		{
			name: "no newer status",
			want: map[*Controller]any{a: "a old", b: "b old"},
		},
		{
			name:         "newer status pushed before retry was scheduled, then written",
			beforeRetry:  func(wq *WorkQueue) { wq.Push(res, a, "a new") },
			whileWaiting: func(wq *WorkQueue) { wq.Pop(sets.New[lockResource]()); wq.Delete(res) },
			want:         map[*Controller]any{b: "b old"},
		},
		{
			name:         "newer status written while waiting",
			whileWaiting: writeNewer,
			want:         map[*Controller]any{b: "b old"},
		},
		{
			name:         "newer status queued",
			whileWaiting: func(wq *WorkQueue) { wq.Push(res, a, "a new") },
			want:         map[*Controller]any{a: "a new", b: "b old"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			wq := &WorkQueue{cache: map[lockResource]cacheEntry{}}
			wq.Push(res, a, "a old")
			wq.Push(res, b, "b old")
			e := wq.Pop(sets.New[lockResource]())
			wq.Delete(res)
			if tt.beforeRetry != nil {
				tt.beforeRetry(wq)
			}
			wq.awaitRetry(&e)
			if tt.whileWaiting != nil {
				tt.whileWaiting(wq)
			}

			wq.requeue(&e)
			g.Expect(wq.Pop(sets.New[lockResource]()).perControllerStatus).To(Equal(tt.want))
			g.Expect(wq.Length()).To(Equal(0))
			g.Expect(wq.retrying).To(BeEmpty())
		})
	}
}

// TestWorkerPoolSkipsStaleGeneration verifies the guard that stops a status computed for an old
// generation from being written over a newer object.
func TestWorkerPoolSkipsStaleGeneration(t *testing.T) {
	g := NewWithT(t)
	wrote := make(chan struct{}, 1)
	mgr := NewManager(nil)
	c := mgr.CreateIstioStatusController(func(status Manipulator, context any) {})
	workers := NewWorkerPool(func(_ *config.Config) {
		wrote <- struct{}{}
	}, func(_ Resource) *config.Config {
		// live object has moved on
		return &config.Config{Meta: config.Meta{Generation: 12}}
	}, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workers.Run(ctx)

	stale := Resource{
		GroupVersionResource: schema.GroupVersionResource{Group: "r1", Version: "r1"},
		Namespace:            "r1",
		Name:                 "r1",
		Generation:           "11",
	}
	workers.Push(stale, c, nil)

	g.Consistently(wrote, 100*time.Millisecond).ShouldNot(Receive())
}
