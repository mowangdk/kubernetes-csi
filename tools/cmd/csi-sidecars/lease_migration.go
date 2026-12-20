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
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/connection"
	csileaderelection "github.com/kubernetes-csi/csi-lib-utils/leaderelection"
	csirpc "github.com/kubernetes-csi/csi-lib-utils/rpc"
	"github.com/kubernetes-csi/csi-lib-utils/standardflags"
	"github.com/kubernetes-csi/csi-sidecars/cmd/csi-sidecars/config"
	"github.com/kubernetes-csi/csi-sidecars/pkg/attacher/pkg/features"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientleaderelection "k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog/v2"
)

func init() {
	// All AIO controllers must drain their workers before handing off Leases.
	runtime.Must(utilfeature.DefaultMutableFeatureGate.OverrideDefault(features.ReleaseLeaderElectionOnExit, true))
}

type leaseRef struct {
	namespace string
	name      string
}

// Let client-go retry contention and transient failures, but stop AIO on
// permanent errors instead of staying Ready without starting workers.
type electionLeaseLock struct {
	resourcelock.Interface
	failElection func(error)
}

func isPermanentLeaseError(verb string, err error) bool {
	// A missing Lease can be created. NotFound on create means the
	// target itself (for example, the namespace) is missing.
	return apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) ||
		apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) ||
		(verb == "create" && apierrors.IsNotFound(err))
}

func (l electionLeaseLock) checkElectionError(verb string, err error) error {
	if err != nil && isPermanentLeaseError(verb, err) {
		l.failElection(fmt.Errorf("%s Lease %s: %w", verb, l.Describe(), err))
	}
	return err
}

func (l electionLeaseLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	record, raw, err := l.Interface.Get(ctx)
	return record, raw, l.checkElectionError("get", err)
}

func (l electionLeaseLock) Create(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.checkElectionError("create", l.Interface.Create(ctx, record))
}

func (l electionLeaseLock) Update(ctx context.Context, record resourcelock.LeaderElectionRecord) error {
	return l.checkElectionError("update", l.Interface.Update(ctx, record))
}

// Validate the election configuration and check legacy Lease reads before
// reporting readiness. An absent Lease is created during election.
func preflightLeases(ctx context.Context, client kubernetes.Interface, refs []leaseRef, opts standardflags.SidecarConfiguration) error {
	for i, ref := range refs {
		meta := metav1.ObjectMeta{Name: ref.name, Namespace: ref.namespace}
		if i == 0 {
			meta.Labels = opts.LeaderElectionLabels
		} else if ref == refs[0] {
			return fmt.Errorf("legacy Lease %s/%s equals the consolidated Lease", ref.namespace, ref.name)
		}
		if errs := validation.ValidateObjectMeta(&meta, true, validation.NameIsDNSSubdomain, field.NewPath("metadata")); len(errs) > 0 {
			return fmt.Errorf("invalid Lease %s/%s: %w", ref.namespace, ref.name, errs.ToAggregate())
		}
	}
	for _, ref := range refs[1:] {
		err := wait.PollUntilContextCancel(ctx, opts.LeaderElectionRetryPeriod, true, func(ctx context.Context) (bool, error) {
			_, err := client.CoordinationV1().Leases(ref.namespace).Get(ctx, ref.name, metav1.GetOptions{})
			if err == nil || apierrors.IsNotFound(err) {
				return true, nil
			}
			if isPermanentLeaseError("get", err) {
				return false, err
			}
			klog.ErrorS(err, "Retrying legacy Lease read", "namespace", ref.namespace, "name", ref.name)
			return false, nil
		})
		if err != nil {
			return fmt.Errorf("read legacy Lease %s/%s: %w", ref.namespace, ref.name, err)
		}
	}
	return nil
}

// Bound individual requests without imposing a deadline on the handoff or on
// the controllers' long-running watches.
func newElectionClient(config *rest.Config, renewDeadline time.Duration) (*kubernetes.Clientset, error) {
	cfg := *config
	if timeout := renewDeadline / 2; cfg.Timeout == 0 || cfg.Timeout > timeout {
		cfg.Timeout = timeout
	}
	return kubernetes.NewForConfig(&cfg)
}

// All replicas initialize their controllers. Only the elected replica opens the
// worker gate, after acquiring all required Leases.
func runWithConsolidatedLease(ctx context.Context, kubeConfig *rest.Config, enabled map[string]bool, run func(context.Context) error) error {
	opts := standardflags.Configuration
	client, err := newElectionClient(kubeConfig, opts.LeaderElectionRenewDeadline)
	if err != nil {
		return fmt.Errorf("create leader election client: %w", err)
	}

	startupCtx, cancelStartup := context.WithCancel(ctx)
	defer cancelStartup()
	go func() {
		select {
		case <-processShutdown:
			cancelStartup()
		case <-startupCtx.Done():
		}
	}()
	lookupCtx, cancelLookup := context.WithTimeout(startupCtx, 30*time.Second)
	defer cancelLookup()
	conn, err := connection.ConnectWithoutMetrics(lookupCtx, opts.CSIAddress)
	if err != nil {
		if shutdownRequested() {
			return nil
		}
		return fmt.Errorf("connect to CSI driver for Lease migration: %w", err)
	}
	driverName, err := csirpc.GetDriverName(lookupCtx, conn)
	conn.Close()
	if err != nil {
		if shutdownRequested() {
			return nil
		}
		return fmt.Errorf("get CSI driver name for Lease migration: %w", err)
	}
	if shutdownRequested() {
		return nil
	}

	namespace := opts.LeaderElectionNamespace
	if namespace == "" {
		namespace = defaultLeaderElectionNamespace()
	}
	consolidated := leaseRef{namespace: namespace, name: sanitizeLeaderElectionName("csi-sidecars-" + driverName)}
	legacy, err := legacyLeaseRefs(driverName, namespace, enabled, &config.Configuration)
	if err != nil {
		return err
	}
	refs := append([]leaseRef{consolidated}, legacy...)
	if err := preflightLeases(startupCtx, client, refs, opts); err != nil {
		if shutdownRequested() {
			return nil
		}
		return err
	}
	cancelStartup()

	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("get leader election identity: %w", err)
	}
	// Legacy sidecars use only the hostname. A process-unique suffix prevents an
	// AIO container in the same Pod from mistaking their active Lease for its own.
	identity := sanitizeLeaderElectionName(hostname + "-" + string(uuid.NewUUID()))
	gate := &electionGate{initialized: make(chan *http.ServeMux), leading: make(chan struct{})}
	controllerCtx, stopControllers := context.WithCancel(ctx)
	defer stopControllers()
	done := make(chan error, 1)
	go func() { done <- run(context.WithValue(controllerCtx, electionGateKey{}, gate)) }()
	health := clientleaderelection.NewLeaderHealthzAdaptor(csileaderelection.DefaultHealthCheckTimeout)
	if ready, err := gate.waitForInitialization(len(enabled), done, health); !ready {
		return err
	}
	return runLeaseElections(ctx, client, refs, identity, opts, health, gate.leading, done, stopControllers)
}

// The first Lease elects the AIO leader. That replica alone contends for the
// remaining Leases. Keep renewing all of them until the workers have drained.
func runLeaseElections(ctx context.Context, client kubernetes.Interface, refs []leaseRef, identity string, opts standardflags.SidecarConfiguration, health *clientleaderelection.HealthzAdaptor, leading chan struct{}, controllersDone <-chan error, stopControllers context.CancelFunc) error {
	electionCtx, stop := context.WithCancelCause(ctx)
	failElection := func(err error) {
		stop(err)
		stopControllers()
	}
	var elections sync.WaitGroup
	var started []resourcelock.Interface
	defer func() {
		stop(nil)
		elections.Wait()
	}()

	// Once controllersDone fires, no new workers can start. Stop renewal
	// before explicitly releasing, so a late renewal cannot retake a Lease.
	finish := func(err error) error {
		if cause := context.Cause(electionCtx); cause != nil {
			return errors.Join(err, cause)
		}
		stop(nil)
		elections.Wait()
		if !utilfeature.DefaultFeatureGate.Enabled(features.ReleaseLeaderElectionOnExit) {
			return err
		}

		// A write may have committed even if its response was lost. Check
		// ownership on the server and attempt each release once in parallel.
		var releases sync.WaitGroup
		errs := make([]error, len(started))
		for i, lock := range started {
			releases.Go(func() {
				errs[i] = releaseLease(lock, opts.LeaderElectionRenewDeadline)
			})
		}
		releases.Wait()
		return errors.Join(err, errors.Join(errs...))
	}

	// Win the AIO Lease first, then start all legacy elections in parallel.
	for i, batch := range [][]leaseRef{refs[:1], refs[1:]} {
		// Each elector reports once, even if shutdown stops the waiter early.
		acquired := make(chan struct{}, len(batch))
		for _, ref := range batch {
			var labels map[string]string
			if i == 0 {
				labels = opts.LeaderElectionLabels
			}
			lock, err := newLeaseLock(client, ref, identity, labels)
			if err != nil {
				return err
			}
			cfg := leaseElectionConfig(electionLeaseLock{Interface: lock, failElection: failElection}, opts, clientleaderelection.LeaderCallbacks{
				OnStartedLeading: func(context.Context) { acquired <- struct{}{} },
				OnStoppedLeading: func() {
					if electionCtx.Err() == nil {
						failElection(fmt.Errorf("lost Lease %s/%s", ref.namespace, ref.name))
					}
				},
			})
			elector, err := clientleaderelection.NewLeaderElector(cfg)
			if err != nil {
				return err
			}
			if i == 0 && health != nil {
				health.SetLeaderElection(elector)
			}
			started = append(started, lock)
			elections.Go(func() { elector.Run(electionCtx) })
		}
		for range batch {
			select {
			case <-acquired:
			case <-electionCtx.Done():
				return context.Cause(electionCtx)
			case err := <-controllersDone:
				return finish(err)
			}
		}
	}
	if err := context.Cause(electionCtx); err != nil {
		return err
	}
	close(leading)
	select {
	case <-electionCtx.Done():
		return context.Cause(electionCtx)
	case err := <-controllersDone:
		return finish(err)
	}
}

func leaseElectionConfig(lock resourcelock.Interface, opts standardflags.SidecarConfiguration, callbacks clientleaderelection.LeaderCallbacks) clientleaderelection.LeaderElectionConfig {
	return clientleaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: opts.LeaderElectionLeaseDuration,
		RenewDeadline: opts.LeaderElectionRenewDeadline,
		RetryPeriod:   opts.LeaderElectionRetryPeriod,
		// client-go also releases on renewal failure, before the controller stops.
		ReleaseOnCancel: false,
		Callbacks:       callbacks,
	}
}

func releaseLease(lock resourcelock.Interface, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	record, _, err := lock.Get(ctx)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Lease %s for release: %w", lock.Describe(), err)
	}
	if record.HolderIdentity != lock.Identity() {
		return nil
	}
	// Update uses the version read above, so a new holder cannot be overwritten.
	record.HolderIdentity = ""
	record.LeaseDurationSeconds = 1
	record.RenewTime = metav1.Now()
	if err := lock.Update(ctx, *record); err != nil {
		return fmt.Errorf("release Lease %s: %w", lock.Describe(), err)
	}
	return nil
}

func shutdownRequested() bool {
	select {
	case <-processShutdown:
		return true
	default:
		return false
	}
}

func newLeaseLock(client kubernetes.Interface, ref leaseRef, identity string, labels map[string]string) (resourcelock.Interface, error) {
	lock, err := resourcelock.NewWithLabels(resourcelock.LeasesResourceLock, ref.namespace, ref.name,
		client.CoreV1(), client.CoordinationV1(), resourcelock.ResourceLockConfig{Identity: identity}, labels)
	if err != nil {
		return nil, fmt.Errorf("create Lease lock %s/%s: %w", ref.namespace, ref.name, err)
	}
	return lock, nil
}

func legacyLeaseRefs(driverName, namespace string, enabled map[string]bool, cfg *config.AIOConfiguration) ([]leaseRef, error) {
	if !cfg.LegacyLeaseElection {
		return nil, nil
	}
	configured := map[string]leaseRef{}
	if overrides := cfg.LegacyLeaseOverrides; overrides != "" {
		for _, entry := range strings.Split(overrides, ",") {
			controller, location, ok := strings.Cut(entry, "=")
			ns, name, hasSlash := strings.Cut(location, "/")
			if !ok || !hasSlash || ns == "" || name == "" || strings.Contains(name, "/") || !enabled[controller] {
				return nil, fmt.Errorf("invalid legacy Lease override %q: expected enabled-controller=namespace/name", entry)
			}
			if _, exists := configured[controller]; exists {
				return nil, fmt.Errorf("duplicate legacy Lease override for %s", controller)
			}
			configured[controller] = leaseRef{namespace: ns, name: name}
		}
	}

	defaults := map[string]string{
		"attacher":    "external-attacher-leader-" + driverName,
		"provisioner": strings.ReplaceAll(driverName, "/", "-"),
		"resizer":     "external-resizer-" + sanitizeLeaderElectionName(driverName),
		"snapshotter": "external-snapshotter-leader-" + strings.ReplaceAll(driverName, "/", "-"),
	}
	var names []string
	for name := range enabled {
		names = append(names, name)
	}
	sort.Strings(names)
	refs := make([]leaseRef, 0, len(names))
	seen := map[leaseRef]bool{}
	for _, controller := range names {
		ref, ok := configured[controller]
		if !ok {
			ref = leaseRef{namespace: namespace, name: sanitizeLeaderElectionName(defaults[controller])}
		}
		if seen[ref] {
			return nil, fmt.Errorf("multiple controllers use legacy Lease %s/%s", ref.namespace, ref.name)
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs, nil
}
