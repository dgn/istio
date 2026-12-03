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

package controllers

import (
	"fmt"
	"testing"
	"time"

	"go.uber.org/atomic"
	"k8s.io/apimachinery/pkg/types"

	"istio.io/istio/pkg/test/util/assert"
	"istio.io/istio/pkg/test/util/retry"
)

func TestQueue(t *testing.T) {
	handles := atomic.NewInt32(0)
	q := NewQueue("custom", WithReconciler(func(key types.NamespacedName) error {
		handles.Inc()
		return nil
	}))
	q.Add(types.NamespacedName{Name: "something"})
	stop := make(chan struct{})
	go q.Run(stop)
	retry.UntilOrFail(t, q.HasSynced, retry.Delay(time.Microsecond))
	assert.Equal(t, handles.Load(), 1)
	q.Add(types.NamespacedName{Name: "something else"})
	close(stop)
	assert.NoError(t, q.WaitForClose(time.Second))
	// event 2 is guaranteed to happen from WaitForClose
	assert.Equal(t, handles.Load(), 2)
}

func TestQueueWorkers(t *testing.T) {
	cases := []struct {
		name    string
		workers int
		want    int32
	}{
		{"default", 0, 1},
		{"multiple", 3, 3},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			running, peak := atomic.NewInt32(0), atomic.NewInt32(0)
			release := make(chan struct{})
			q := NewQueue("test",
				WithWorkers(tt.workers),
				WithReconciler(func(key types.NamespacedName) error {
					n := running.Inc()
					for {
						if p := peak.Load(); n <= p || peak.CompareAndSwap(p, n) {
							break
						}
					}
					<-release
					running.Dec()
					return nil
				}))
			for i := range 5 {
				q.Add(types.NamespacedName{Name: fmt.Sprint(i)})
			}
			stop := make(chan struct{})
			go q.Run(stop)
			assert.EventuallyEqual(t, peak.Load, tt.want)
			assert.Consistently(t, peak.Load, tt.want, 50*time.Millisecond)
			close(release)
			close(stop)
			assert.NoError(t, q.WaitForClose(time.Second))
		})
	}
}
