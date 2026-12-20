/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/standardflags"
	"github.com/kubernetes-csi/csi-sidecars/cmd/csi-sidecars/config"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	clientleaderelection "k8s.io/client-go/tools/leaderelection"
)

func TestLegacyLeaseRefs(t *testing.T) {
	enabled := map[string]bool{"attacher": true, "provisioner": true, "resizer": true, "snapshotter": true}
	want := []leaseRef{
		{namespace: "csi", name: "external-attacher-leader-example-csi-io"},
		{namespace: "csi", name: "example-csi-io"},
		{namespace: "csi", name: "external-resizer-example-csi-io"},
		{namespace: "csi", name: "external-snapshotter-leader-example-csi-io"},
	}
	cfg := &config.AIOConfiguration{LegacyLeaseElection: true}
	got, err := legacyLeaseRefs("example.csi.io", "csi", enabled, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default legacy Leases = %#v, want %#v", got, want)
	}

	cfg.LegacyLeaseOverrides = "attacher=old-namespace/custom-attacher,resizer=another-namespace/custom-resizer"
	got, err = legacyLeaseRefs("example.csi.io", "csi", enabled, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want[0] = leaseRef{namespace: "old-namespace", name: "custom-attacher"}
	want[2] = leaseRef{namespace: "another-namespace", name: "custom-resizer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overridden legacy Leases = %#v, want %#v", got, want)
	}

	for _, overrides := range []string{
		"attacher=old-namespace/custom,attacher=old-namespace/other",
		"attacher=missing-name",
		"other=old-namespace/custom",
		"attacher=old-namespace/shared,resizer=old-namespace/shared",
	} {
		cfg.LegacyLeaseOverrides = overrides
		if _, err := legacyLeaseRefs("example.csi.io", "csi", enabled, cfg); err == nil {
			t.Errorf("accepted invalid legacy Lease overrides %q", overrides)
		}
	}
}

func TestLegacyLeaseElectionDisabled(t *testing.T) {
	cfg := &config.AIOConfiguration{
		LegacyLeaseElection:  false,
		LegacyLeaseOverrides: "attacher=other-namespace/custom-attacher",
	}
	enabled := map[string]bool{"attacher": true, "provisioner": true}
	refs, err := legacyLeaseRefs("example.csi.io", "csi", enabled, cfg)
	if err != nil || len(refs) != 0 {
		t.Fatalf("disabled legacy election returned Leases %v, error %v", refs, err)
	}
}

func migrationTestOptions() standardflags.SidecarConfiguration {
	return standardflags.SidecarConfiguration{
		LeaderElectionLeaseDuration: 2 * time.Second,
		LeaderElectionRenewDeadline: time.Second,
		LeaderElectionRetryPeriod:   20 * time.Millisecond,
	}
}

func TestElectionRequestTimeoutAllowsRetry(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reads.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	opts := migrationTestOptions()
	cfg := &rest.Config{Host: server.URL}
	client, err := newElectionClient(cfg, opts.LeaderElectionRenewDeadline)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Timeout != 0 {
		t.Fatal("election timeout leaked into the controller config")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := preflightLeases(ctx, client, []leaseRef{{"csi", "aio"}, {"csi", "attacher"}}, opts); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 2 {
		t.Fatalf("expected a new request after the first timed out, got %d reads", reads.Load())
	}
}

func TestPreflightRejectsInvalidLeaseMetadata(t *testing.T) {
	for _, tc := range []struct {
		ref   leaseRef
		field string
	}{
		{leaseRef{"csi", "Bad_Name"}, "metadata.name"},
		{leaseRef{"bad.ns", "attacher"}, "metadata.namespace"},
	} {
		refs := []leaseRef{{"csi", "aio"}, tc.ref}
		err := preflightLeases(t.Context(), fake.NewClientset(), refs, migrationTestOptions())
		if err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("expected invalid %s for %v, got %v", tc.field, tc.ref, err)
		}
	}
}

func TestPreflightLeaseReads(t *testing.T) {
	refs := []leaseRef{{"csi", "aio"}, {"legacy", "attacher"}}
	denied := apierrors.NewForbidden(coordinationv1.Resource("leases"), "attacher", errors.New("denied"))
	for _, tc := range []struct {
		name     string
		firstErr error
		wantErr  error
		reads    int
	}{
		{"retry then absent", apierrors.NewServiceUnavailable("unavailable"), nil, 2},
		{"permission denied", denied, denied, 1},
		{"shutdown during retry", apierrors.NewTooManyRequests("throttled", 0), context.Canceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			client := fake.NewClientset()
			reads := 0
			client.PrependReactor("get", "leases", func(clienttesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads == 1 {
					if tc.wantErr == context.Canceled {
						cancel()
					}
					return true, nil, tc.firstErr
				}
				return false, nil, nil
			})
			err := preflightLeases(ctx, client, refs, migrationTestOptions())
			if !errors.Is(err, tc.wantErr) || reads != tc.reads {
				t.Fatalf("got %d reads and %v, want %d reads and %v", reads, err, tc.reads, tc.wantErr)
			}
		})
	}
}

func migrationTestLease(ref leaseRef, holder, marker string) *coordinationv1.Lease {
	duration := int32(30)
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.namespace, Name: ref.name},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &duration,
			RenewTime:            &metav1.MicroTime{Time: time.Now()},
		},
	}
	if marker != "" {
		lease.Annotations = map[string]string{"aio.csi.k8s.io/migration-status": marker}
	}
	return lease
}

func TestConsolidatedLeaseIsNotReleasedOnRenewalFailure(t *testing.T) {
	ref := leaseRef{namespace: "csi", name: "aio"}
	client := fake.NewClientset()
	lock, err := newLeaseLock(client, ref, "leader", nil)
	if err != nil {
		t.Fatal(err)
	}
	var failRenew atomic.Bool
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		lease := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
		if failRenew.Load() && lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
			return true, nil, errors.New("renewal unavailable")
		}
		return false, nil, nil
	})
	opts := migrationTestOptions()
	opts.LeaderElectionRenewDeadline = 300 * time.Millisecond
	started := make(chan struct{})
	stopped := make(chan struct{})
	drained := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		clientleaderelection.RunOrDie(context.Background(), leaseElectionConfig(lock, opts,
			clientleaderelection.LeaderCallbacks{
				OnStartedLeading: func(ctx context.Context) {
					close(started)
					<-ctx.Done()
					<-drained
				},
				OnStoppedLeading: func() { close(stopped) },
			}))
	}()
	awaitElectionEvent(t, "consolidated leader", started)
	failRenew.Store(true)
	awaitElectionEvent(t, "renewal failure", stopped)
	lease, err := client.CoordinationV1().Leases(ref.namespace).Get(context.Background(), ref.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "leader" {
		t.Fatalf("Lease released before controller drain: %#v", lease.Spec.HolderIdentity)
	}
	close(drained)
	awaitElectionEvent(t, "election exit", finished)
}

func TestReleaseConsolidatedLease(t *testing.T) {
	ref := leaseRef{namespace: "csi", name: "aio"}
	for _, holder := range []string{"leader", "other"} {
		t.Run(holder, func(t *testing.T) {
			client := fake.NewClientset(migrationTestLease(ref, holder, "completed"))
			lock, err := newLeaseLock(client, ref, "leader", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := releaseLease(lock, time.Second); err != nil {
				t.Fatal(err)
			}
			lease, err := client.CoordinationV1().Leases(ref.namespace).Get(context.Background(), ref.name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want := holder
			if holder == "leader" {
				want = ""
			}
			if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != want || lease.Annotations["aio.csi.k8s.io/migration-status"] != "completed" {
				t.Fatalf("unexpected released Lease: %#v", lease)
			}
		})
	}
}

func TestStandbyDoesNotContendForLegacyLeases(t *testing.T) {
	refs := []leaseRef{{"csi", "aio"}, {"legacy", "attacher"}, {"legacy", "resizer"}}
	client := fake.NewClientset(migrationTestLease(refs[0], "other-aio", ""))
	drained := make(chan error)
	var reads int
	client.PrependReactor("get", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "csi" {
			reads++
			if reads == 2 {
				close(drained)
			}
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := runLeaseElections(ctx, client, refs, "new", migrationTestOptions(), nil, make(chan struct{}), drained, cancel); err != nil {
		t.Fatal(err)
	}
	for _, action := range client.Actions() {
		if action.GetNamespace() == "legacy" {
			t.Fatalf("standby attempted %s on a legacy Lease", action.GetVerb())
		}
	}
}

// Regression for https://github.com/kubernetes-csi/kubernetes-csi/issues/10.
func TestRollingHandoffAcquiresLegacyLeasesInParallel(t *testing.T) {
	aio := leaseRef{"csi", "aio"}
	old := leaseRef{"csi", "attacher"}
	free := leaseRef{"csi", "resizer"}
	refs := []leaseRef{aio, old, free}
	client := fake.NewClientset(migrationTestLease(aio, "", "completed"), migrationTestLease(old, "individual", ""))
	leading := make(chan struct{})
	drained := make(chan error, 1)
	result := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	observedOld := make(chan struct{})
	createdFree := make(chan struct{})
	var once sync.Once
	client.PrependReactor("get", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() == old.name {
			once.Do(func() { close(observedOld) })
		}
		return false, nil, nil
	})
	client.PrependReactor("create", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.CreateAction).GetObject().(*coordinationv1.Lease).Name == free.name {
			close(createdFree)
		}
		return false, nil, nil
	})
	go func() {
		result <- runLeaseElections(ctx, client, refs, "new", migrationTestOptions(), nil, leading, drained, cancel)
	}()
	awaitElectionEvent(t, "legacy Lease contention", observedOld)
	awaitElectionEvent(t, "resizer acquisition while attacher is held", createdFree)
	leases := client.CoordinationV1().Leases(old.namespace)
	resizer, err := leases.Get(ctx, free.name, metav1.GetOptions{})
	if err != nil || resizer.Spec.HolderIdentity == nil || *resizer.Spec.HolderIdentity != "new" {
		t.Fatalf("resizer was not acquired while attacher was held: %v, %v", resizer, err)
	}
	select {
	case <-leading:
		t.Fatal("workers started while individual was still leader")
	default:
	}

	legacy, err := leases.Get(ctx, old.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	*legacy.Spec.HolderIdentity = ""
	if _, err := leases.Update(ctx, legacy, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitElectionEvent(t, "workers after individual exits", leading)
	for _, ref := range refs {
		lease, err := leases.Get(ctx, ref.name, metav1.GetOptions{})
		if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "new" {
			t.Fatalf("running workers without Lease %s: %v, %v", ref.name, lease, err)
		}
	}
	drained <- nil
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		lease, err := leases.Get(ctx, ref.name, metav1.GetOptions{})
		if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "" {
			t.Fatalf("Lease %s still held after drain: %v, %v", ref.name, lease, err)
		}
	}
}

func TestShutdownDuringPartialAcquisition(t *testing.T) {
	refs := []leaseRef{{"csi", "aio"}, {"legacy", "attacher"}, {"legacy", "resizer"}}
	client := fake.NewClientset(migrationTestLease(refs[2], "standalone", ""))
	drained := make(chan error)
	leading := make(chan struct{})
	client.PrependReactor("create", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.CreateAction).GetObject().(*coordinationv1.Lease).Name == "attacher" {
			close(drained)
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := runLeaseElections(ctx, client, refs, "new", migrationTestOptions(), nil, leading, drained, cancel); err != nil {
		t.Fatal(err)
	}
	select {
	case <-leading:
		t.Fatal("started workers without the resizer Lease")
	default:
	}
	for i, want := range []string{"", "", "standalone"} {
		ref := refs[i]
		lease, err := client.CoordinationV1().Leases(ref.namespace).Get(ctx, ref.name, metav1.GetOptions{})
		if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != want {
			t.Fatalf("expected holder %q for %s after shutdown, got %v, %v", want, ref.name, lease, err)
		}
	}
}

func TestShutdownReleasesLeaseAfterLostCreateResponse(t *testing.T) {
	ref := leaseRef{"csi", "aio"}
	client := fake.NewClientset()
	drained := make(chan error)
	client.PrependReactor("create", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		// The API server committed the write, but the elector never saw success.
		obj := action.(clienttesting.CreateAction).GetObject()
		if err := client.Tracker().Create(action.GetResource(), obj, action.GetNamespace()); err != nil {
			return true, nil, err
		}
		close(drained)
		return true, nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	leading := make(chan struct{})
	if err := runLeaseElections(ctx, client, []leaseRef{ref}, "new", migrationTestOptions(), nil, leading, drained, cancel); err != nil {
		t.Fatal(err)
	}
	select {
	case <-leading:
		t.Fatal("started workers without confirming acquisition")
	default:
	}
	lease, err := client.CoordinationV1().Leases(ref.namespace).Get(ctx, ref.name, metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "" {
		t.Fatalf("Lease still held after lost response: %v, %v", lease, err)
	}
}

func TestReleaseFailureDoesNotRetryOrSkipOtherLeases(t *testing.T) {
	refs := []leaseRef{{"csi", "aio"}, {"csi", "attacher"}, {"csi", "provisioner"}, {"csi", "resizer"}, {"csi", "snapshotter"}}
	client := fake.NewClientset()
	failure := apierrors.NewServiceUnavailable("release failed")
	var attempts atomic.Int32
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		lease := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
		if lease.Name == "resizer" && *lease.Spec.HolderIdentity == "" {
			attempts.Add(1)
			return true, nil, failure
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	leading := make(chan struct{})
	drained := make(chan error)
	result := make(chan error, 1)
	go func() {
		result <- runLeaseElections(ctx, client, refs, "new", migrationTestOptions(), nil, leading, drained, cancel)
	}()
	awaitElectionEvent(t, "all Leases acquired", leading)
	close(drained)
	if err := <-result; !errors.Is(err, failure) || !strings.Contains(err.Error(), "csi/resizer") || attempts.Load() != 1 {
		t.Fatalf("expected a single failed release, got %d attempts and %v", attempts.Load(), err)
	}
	for _, ref := range refs {
		want := ""
		if ref.name == "resizer" {
			want = "new"
		}
		lease, err := client.CoordinationV1().Leases(ref.namespace).Get(ctx, ref.name, metav1.GetOptions{})
		if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != want {
			t.Fatalf("expected holder %q for %s after shutdown, got %v, %v", want, ref.name, lease, err)
		}
	}
}

func TestLeaseElectionErrors(t *testing.T) {
	aio, legacy := leaseRef{"csi", "aio"}, leaseRef{"legacy", "attacher"}
	leases := coordinationv1.Resource("leases")
	denied := apierrors.NewForbidden(leases, legacy.name, errors.New("access denied"))
	for _, tc := range []struct {
		verb  string
		err   error
		retry bool
	}{
		{"get", denied, false},
		{"create", denied, false},
		{"update", denied, false},
		{"get", apierrors.NewUnauthorized("unauthorized"), false},
		{"get", apierrors.NewBadRequest("bad request"), false},
		{"create", apierrors.NewInvalid(coordinationv1.SchemeGroupVersion.WithKind("Lease").GroupKind(), legacy.name, nil), false},
		{"create", apierrors.NewNotFound(coordinationv1.Resource("namespaces"), legacy.namespace), false},
		{"get", apierrors.NewTooManyRequests("throttled", 0), true},
		{"get", context.DeadlineExceeded, true},
		{"create", apierrors.NewServiceUnavailable("unavailable"), true},
		{"create", apierrors.NewAlreadyExists(leases, legacy.name), true},
		{"update", apierrors.NewConflict(leases, legacy.name, errors.New("conflict")), true},
		{"update", apierrors.NewNotFound(leases, legacy.name), true},
	} {
		t.Run(tc.verb+"/"+string(apierrors.ReasonForError(tc.err)), func(t *testing.T) {
			var objects []runtime.Object
			if tc.verb == "update" {
				objects = append(objects, migrationTestLease(legacy, "", ""))
			}
			client := fake.NewClientset(objects...)
			attempts := 0
			client.PrependReactor(tc.verb, "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() == legacy.namespace {
					attempts++
					if attempts == 1 {
						return true, nil, tc.err
					}
				}
				return false, nil, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			workerCtx, stopWorkers := context.WithCancel(ctx)
			defer stopWorkers()
			leading := make(chan struct{})
			drained := make(chan error)
			go func() {
				select {
				case <-leading:
					close(drained)
				case <-ctx.Done():
				}
			}()
			err := runLeaseElections(ctx, client, []leaseRef{aio, legacy}, "new", migrationTestOptions(), nil, leading, drained, stopWorkers)
			if tc.retry {
				if err != nil || attempts < 2 {
					t.Fatalf("expected successful acquisition after retry, got %d attempts, error %v", attempts, err)
				}
				return
			}
			if attempts != 1 || !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.verb+" Lease legacy/attacher") {
				t.Fatalf("expected immediate election failure, got %d attempts, error %v", attempts, err)
			}
			if workerCtx.Err() != context.Canceled {
				t.Fatalf("workers were not stopped after election failure: %v", workerCtx.Err())
			}
			select {
			case <-leading:
				t.Fatal("worker gate opened without acquiring the legacy Lease")
			default:
			}
		})
	}
}

func TestLegacyLeaseRenewalFailureStopsWorkers(t *testing.T) {
	client := fake.NewClientset()
	var fail atomic.Bool
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		lease := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
		if fail.Load() && lease.Name == "attacher" {
			return true, nil, errors.New("renewal failed")
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	leading := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- runLeaseElections(ctx, client, []leaseRef{{"csi", "aio"}, {"csi", "attacher"}}, "leader",
			migrationTestOptions(), nil, leading, make(chan error), stop)
	}()
	awaitElectionEvent(t, "workers", leading)
	fail.Store(true)
	if err := <-result; err == nil || !strings.Contains(err.Error(), "lost Lease csi/attacher") {
		t.Fatalf("unexpected election result: %v", err)
	}
	awaitElectionEvent(t, "worker cancellation", workerCtx.Done())
}
