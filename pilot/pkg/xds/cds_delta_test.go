// Copyright Istio Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package xds_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/google/go-cmp/cmp"

	networking "istio.io/api/networking/v1alpha3"
	"istio.io/istio/pilot/pkg/model"
	v3 "istio.io/istio/pilot/pkg/xds/v3"
	"istio.io/istio/pilot/test/xds"
	"istio.io/istio/pkg/config"
	"istio.io/istio/pkg/config/schema/gvk"
	"istio.io/istio/pkg/slices"
	"istio.io/istio/pkg/util/sets"
)

// TestCDSDeltaMatchesSotW checks that a Delta CDS client converges to the SotW cluster set while ServiceEntries
// are created, updated and deleted.
//
// It currently fails: filterRelevantUpdates drops the ServiceEntry key of a deleted host once neither the proxy's
// SidecarScope nor its PrevSidecarScope has the host, which happens when an earlier push already rebuilt the scope
// from a PushContext without it. BuildDeltaClusters then never reconciles the host and the cluster stays until the
// next non-delta push. NDS works around the same filtering with staleNameTableKey; CDS has no equivalent yet.
func TestCDSDeltaMatchesSotW(t *testing.T) {
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			// nolint: gosec // deterministic seed keeps failures reproducible
			testCDSDeltaMatchesSotW(t, rand.New(rand.NewSource(seed)))
		})
	}
}

func testCDSDeltaMatchesSotW(t *testing.T, r *rand.Rand) {
	s := xds.NewFakeDiscoveryServer(t, xds.FakeOptions{Configs: []config.Config{
		ndsSidecar("app", &networking.IstioEgressListener{Hosts: []string{"*/*"}}),
	}})
	ads := s.ConnectDeltaADS().WithType(v3.ClusterType).WithID("sidecar~1.1.1.1~client.app~app.svc.cluster.local")
	state := sets.New[string]()
	apply := func(resp *discovery.DeltaDiscoveryResponse) {
		for _, res := range resp.Resources {
			state.Insert(res.Name)
		}
		state.DeleteAll(resp.RemovedResources...)
	}
	sotw := func() []string {
		t.Helper()
		proxy := s.SetupProxy(&model.Proxy{ConfigNamespace: "app"})
		push := model.NewPushContext()
		push.InitContext(s.Env(), nil, nil)
		proxy.SetSidecarScope(push)
		res, _, err := s.Discovery.Generators[v3.ClusterType].Generate(proxy, &model.WatchedResource{TypeUrl: v3.ClusterType},
			&model.PushRequest{Push: push, Forced: true, Start: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return sets.SortedList(sets.New(slices.Map(res, func(r *discovery.Resource) string { return r.Name })...))
	}
	converge := func(step int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			s.EnsureSynced(t)
			diff := cmp.Diff(sotw(), sets.SortedList(state))
			if diff == "" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("step %d: CDS did not converge (-sotw +delta):\n%s", step, diff)
			}
			if resp := ads.ResponseWithin(50 * time.Millisecond); resp != nil {
				apply(resp)
				ads.Request(&discovery.DeltaDiscoveryRequest{ResponseNonce: resp.Nonce})
			}
		}
	}
	apply(ads.RequestResponseAck(&discovery.DeltaDiscoveryRequest{}))
	converge(0)

	type entry struct{ name, namespace string }
	var entries []entry
	namespaces := []string{"app", "ns1", "ns2"}
	randomSE := func(e entry, step int) config.Config {
		hosts := sets.New(fmt.Sprintf("h%d.example.com", r.Intn(5)), fmt.Sprintf("h%d.example.com", r.Intn(5)))
		return ndsServiceEntry(e.name, e.namespace, fmt.Sprintf("240.1.%d.%d", step/250, step%250+1), nil, sets.SortedList(hosts)...)
	}
	for step := 1; step <= 50; step++ {
		var err error
		switch op := r.Intn(3); {
		case op == 0 || len(entries) == 0:
			e := entry{fmt.Sprintf("se-%d", step), namespaces[r.Intn(len(namespaces))]}
			entries = append(entries, e)
			c := randomSE(e, step)
			t.Logf("step %d: create %s/%s %v", step, e.namespace, e.name, c.Spec.(*networking.ServiceEntry).Hosts)
			_, err = s.Store().Create(c)
		case op == 1:
			e := entries[r.Intn(len(entries))]
			c := randomSE(e, step)
			t.Logf("step %d: update %s/%s %v", step, e.namespace, e.name, c.Spec.(*networking.ServiceEntry).Hosts)
			_, err = s.Store().Update(c)
		default:
			i := r.Intn(len(entries))
			t.Logf("step %d: delete %s/%s", step, entries[i].namespace, entries[i].name)
			err = s.Store().Delete(gvk.ServiceEntry, entries[i].name, entries[i].namespace, nil)
			entries = slices.Delete(entries, i)
		}
		if err != nil {
			t.Fatal(err)
		}
		converge(step)
	}
}
