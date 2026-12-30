package k8s

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
)

// fullObjectKinds stream whole objects because their spec or status carries
// attribution foreign keys; every other kind streams PartialObjectMetadata.
var fullObjectKinds = map[schema.GroupVersionKind]bool{
	{Version: "v1", Kind: "PersistentVolumeClaim"}:                                   true,
	{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}:        true,
	{Version: "v1", Kind: "PersistentVolume"}:                                        true,
	{Group: "storage.k8s.io", Version: "v1", Kind: "VolumeAttachment"}:               true,
	{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotContent"}: true,
}

// Cluster-scoped kinds other than Namespace get no watch stream; their
// lifecycle is owned by the discovery pass (see TrackObject).

// initialEventsEnd marks the bookmark terminating sendInitialEvents.
const initialEventsEnd = "k8s.io/initial-events-end"

// watchTimeout is randomized around the apiserver's own 30-60 minute watch
// cutoff so reconnects spread instead of herding.
func watchTimeout() int64 {
	return int64(1800 + rand.IntN(1500))
}

var errKick = errors.New("stream must resync")

type scopeState struct {
	baseline  bool // registered before Start: first snapshot marks pre-existing
	baselined bool // baseline consumed: later snapshots are live evidence
}

// kindStream is one cluster-wide watcher per resource kind, shared by every
// namespace: namespaced kinds filter events by tracked namespace, the
// Namespace kind filters by tracked name, and cluster-scoped kinds filter
// by registered target names — un-related events are dropped at the edge.
type kindStream struct {
	tracker      *K8sTracker
	gvk          schema.GroupVersionKind
	namespaced   bool
	metadataMode bool
	resource     dynamic.ResourceInterface
	meta         metadata.ResourceInterface

	kick chan struct{}

	mu            sync.Mutex
	namespaces    map[string]scopeState
	names         map[string]map[K8sKey]scopeState
	version       string
	synced        bool
	everSynced    bool
	historyLost   bool
	lastSyncErr   string
	versionWarned bool
}

func (t *K8sTracker) streamFor(gvk schema.GroupVersionKind) (*kindStream, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if stream, ok := t.streams[gvk]; ok {
		return stream, nil
	}
	if t.ctx != nil && t.ctx.Err() != nil {
		return nil, t.ctx.Err()
	}
	mapping, err := t.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return nil, err
	}
	stream := &kindStream{
		tracker: t, gvk: gvk,
		namespaced:   mapping.Scope.Name() == meta.RESTScopeNameNamespace,
		metadataMode: !fullObjectKinds[gvk] && t.meta != nil,
		resource:     t.client.Resource(mapping.Resource),
		kick:         make(chan struct{}, 1),
		namespaces:   map[string]scopeState{},
		names:        map[string]map[K8sKey]scopeState{},
	}
	if stream.metadataMode {
		stream.meta = t.meta.Resource(mapping.Resource)
	}
	t.streams[gvk] = stream
	if t.ctx != nil {
		ctx := t.ctx
		t.workers.Go(func() { stream.follow(ctx) })
	}
	return stream, nil
}

func (t *K8sTracker) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ctx != nil
}

// addNamespace tracks a namespace for this kind; a namespace added after the
// first sync forces a full resync so its pre-existing objects are captured.
func (s *kindStream) addNamespace(ctx context.Context, namespace string) {
	s.mu.Lock()
	_, exists := s.namespaces[namespace]
	if !exists {
		s.namespaces[namespace] = scopeState{baseline: !s.tracker.started()}
	}
	needKick := s.everSynced && !exists
	s.mu.Unlock()
	if needKick {
		s.requestResync()
	}
}

// addTarget tracks a cluster-scoped named object. Registering after the
// first sync only requests a resync: the relist flush (from the stream
// goroutine, never under the caller's lock) emits the lookup-done, and the
// list observation migrates any stream-admitted record to the registered
// scope so gap relists can reconcile it. The kick channel holds one pending
// signal, so concurrent registrations coalesce into one watch-cache-served
// LIST per kind whose flush covers every registered scope.
func (s *kindStream) addTarget(key K8sKey) {
	s.mu.Lock()
	keys := s.names[key.Name]
	if keys == nil {
		keys = map[K8sKey]scopeState{}
		s.names[key.Name] = keys
	}
	_, exists := keys[key]
	if !exists {
		keys[key] = scopeState{baseline: !s.tracker.started()}
	}
	needKick := s.everSynced && !exists
	s.mu.Unlock()
	if needKick {
		s.requestResync()
	}
}

func (s *kindStream) requestResync() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func lookupDone(key K8sKey) Observation {
	return Observation{Event: core.Event[K8sKey]{Type: core.EventLookupDone, Key: key}, Scope: key}
}

// follow drives sync-then-stream cycles until the tracker context ends.
// Startup failures before the first successful sync are silent retries: the
// readiness gate only opens on a clean sync, never on gaps.
func (s *kindStream) follow(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.cycle(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errKick) {
			s.mu.Lock()
			s.version = ""
			s.mu.Unlock()
			continue
		}
		if err != nil {
			s.recordFailure(ctx, err)
		}
		retry(ctx)
	}
}

// cycle runs one sync-then-stream iteration: establish the baseline (a
// sendInitialEvents watch on first sync, otherwise an unpaginated LIST),
// flush it per tracked scope, then stream live events until the watch ends.
func (s *kindStream) cycle(ctx context.Context) error {
	s.mu.Lock()
	full := s.version == "" || !s.synced
	first := !s.everSynced
	s.mu.Unlock()
	if !full {
		return s.watchOnce(ctx)
	}
	if first {
		items, version, stream, err := s.initialWatch(ctx)
		if err == nil {
			s.flush(ctx, items, version)
			s.markSynced(version)
			return s.drain(ctx, stream)
		}
		if ctx.Err() != nil {
			return err
		}
		if s.tracker.logger != nil {
			s.tracker.logger.Debug("inventory: initial-events watch unavailable; using LIST", "kind", s.gvk.Kind, "err", err)
		}
	}
	items, version, err := s.listAll(ctx)
	if err != nil {
		s.recordSyncError(err)
		return err
	}
	// The watch must be live before scopes are marked ready: opening the
	// gate on a snapshot we cannot watch would miss later resources. On
	// failure the scope stays pending and the startup timeout reports it.
	stream, err := s.openWatch(ctx, version)
	if err != nil {
		s.recordSyncError(err)
		return err
	}
	s.flush(ctx, items, version)
	s.markSynced(version)
	return s.drain(ctx, stream)
}

// watchOnce re-opens a watch from the cursor without relisting.
func (s *kindStream) watchOnce(ctx context.Context) error {
	s.mu.Lock()
	version := s.version
	s.mu.Unlock()
	stream, err := s.openWatch(ctx, version)
	if err != nil {
		return err
	}
	s.emitLookups(ctx)
	return s.drain(ctx, stream)
}

// initialWatch opens a sendInitialEvents watch, staging items until the
// initial-events-end bookmark, then hands the still-live stream to the
// caller; any failure falls back to the LIST path.
func (s *kindStream) initialWatch(ctx context.Context) ([]observation, string, watch.Interface, error) {
	sendInitial := true
	timeout := watchTimeout()
	opts := metav1.ListOptions{
		ResourceVersion: "0", ResourceVersionMatch: metav1.ResourceVersionMatchNotOlderThan,
		SendInitialEvents: &sendInitial, AllowWatchBookmarks: true, TimeoutSeconds: &timeout,
	}
	stream, err := s.openStream(ctx, opts)
	if err != nil {
		return nil, "", nil, err
	}
	staged := map[K8sKey]observation{}
	for {
		select {
		case <-ctx.Done():
			stream.Stop()
			return nil, "", nil, ctx.Err()
		case <-s.kick:
			stream.Stop()
			return nil, "", nil, errKick
		case event, open := <-stream.ResultChan():
			if !open {
				stream.Stop()
				return nil, "", nil, errors.New("initial-events stream ended before the initial-events-end bookmark")
			}
			if event.Type == watch.Error {
				err := apierrors.FromObject(event.Object)
				stream.Stop()
				return nil, "", nil, err
			}
			object, ok := objectMeta(event.Object)
			if !ok || object.GetResourceVersion() == "" {
				stream.Stop()
				return nil, "", nil, errInvalidEvent
			}
			rv := object.GetResourceVersion()
			s.mu.Lock()
			s.version = rv
			s.mu.Unlock()
			if event.Type == watch.Bookmark {
				if object.GetAnnotations()[initialEventsEnd] == "true" {
					items := make([]observation, 0, len(staged))
					for _, item := range staged {
						items = append(items, item)
					}
					slices.SortFunc(items, func(a, b observation) int { return compareKeys(a.item.Key, b.item.Key) })
					return items, rv, stream, nil
				}
				continue
			}
			observed := s.project(object, event.Object)
			if observed.item.Key.Name == "" || observed.item.Key.UID == "" {
				stream.Stop()
				return nil, "", nil, errInvalidEvent
			}
			switch event.Type {
			case watch.Added, watch.Modified:
				staged[observed.item.Key] = observed
			case watch.Deleted:
				delete(staged, observed.item.Key)
			}
		}
	}
}

// listAll fetches one unpaginated snapshot; on 1.31+ clusters the apiserver
// serves it from the watch cache.
func (s *kindStream) listAll(ctx context.Context) ([]observation, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if s.metadataMode {
		list, err := s.meta.List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, "", err
		}
		if list.Continue != "" {
			return nil, "", fmt.Errorf("incomplete LIST response for %s", s.gvk)
		}
		items := make([]observation, 0, len(list.Items))
		for i := range list.Items {
			items = append(items, s.tracker.projectMeta(s.gvk, &list.Items[i]))
		}
		s.warnOpaqueVersion(list.ResourceVersion)
		return items, list.ResourceVersion, nil
	}
	list, err := s.resource.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, "", err
	}
	if metadata, ok := list.Object["metadata"].(map[string]any); ok {
		if token, _ := metadata["continue"].(string); token != "" {
			return nil, "", fmt.Errorf("incomplete LIST response for %s", s.gvk)
		}
	}
	items := make([]observation, 0, len(list.Items))
	for i := range list.Items {
		items = append(items, s.tracker.projectObservation(&list.Items[i]))
	}
	s.warnOpaqueVersion(list.GetResourceVersion())
	return items, list.GetResourceVersion(), nil
}

// flush applies one complete snapshot per tracked scope; incomplete
// snapshots never reach the ledger because callers discard failures first.
// Baseline marking is one-time per scope: only the FIRST snapshot of a
// pre-Start scope flags objects as pre-existing — a resource first seen on
// a later relist is live evidence (or origin-unknown after history loss).
func (s *kindStream) flush(ctx context.Context, items []observation, version string) {
	s.mu.Lock()
	historyLost := s.historyLost
	namespaces := maps.Clone(s.namespaces)
	names := make(map[string]map[K8sKey]scopeState, len(s.names))
	for name, keys := range s.names {
		names[name] = maps.Clone(keys)
	}
	s.mu.Unlock()
	stamp := func(scope *scopeState, item observation) observation {
		item.evidence.Baseline = scope.baseline && !scope.baselined
		item.evidence.OriginUnknown = historyLost
		return item
	}
	var baselinedNs []string
	var baselinedNames []K8sKey
	if s.namespaced {
		byNamespace := make(map[string][]observation, len(namespaces))
		for _, item := range items {
			byNamespace[item.item.Key.Namespace] = append(byNamespace[item.item.Key.Namespace], item)
		}
		for _, ns := range slices.Sorted(maps.Keys(namespaces)) {
			scope := namespaces[ns]
			scopeKey := K8sKey{GVK: s.gvk, Namespace: ns}
			bucket := make([]observation, 0, len(byNamespace[ns]))
			for _, item := range byNamespace[ns] {
				bucket = append(bucket, stamp(&scope, item))
			}
			if scope.baseline && !scope.baselined {
				baselinedNs = append(baselinedNs, ns)
			}
			s.tracker.emit(ctx, Observation{Scope: scopeKey, ResourceVersion: version, list: &scopeList{items: bucket}})
			s.tracker.emit(ctx, lookupDone(scopeKey))
		}
		s.markBaselined(baselinedNs, baselinedNames)
		return
	}
	byName := map[string][]observation{}
	for _, item := range items {
		byName[item.item.Key.Name] = append(byName[item.item.Key.Name], item)
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		registered := make([]K8sKey, 0, len(names[name]))
		for key := range names[name] {
			registered = append(registered, key)
		}
		slices.SortFunc(registered, compareKeys)
		for _, key := range registered {
			scope := names[name][key]
			bucket := make([]observation, 0, 1)
			for _, item := range byName[name] {
				bucket = append(bucket, stamp(&scope, item))
			}
			if scope.baseline && !scope.baselined {
				baselinedNames = append(baselinedNames, key)
			}
			s.tracker.emit(ctx, Observation{Scope: key, ResourceVersion: version, list: &scopeList{items: bucket}})
			s.tracker.emit(ctx, lookupDone(key))
		}
	}
	// Cluster-scoped kinds also report a kind-level sync signal: pre-regis-
	// tration gates readiness on it when discovery runs before any target.
	s.markBaselined(baselinedNs, baselinedNames)
	s.tracker.emit(ctx, lookupDone(K8sKey{GVK: s.gvk}))
}

// markBaselined records that a scope's first snapshot consumed its baseline
// flag; later snapshots treat newly seen UIDs as live evidence.
func (s *kindStream) markBaselined(namespaces []string, names []K8sKey) {
	if len(namespaces) == 0 && len(names) == 0 {
		return
	}
	s.mu.Lock()
	for _, ns := range namespaces {
		if scope, ok := s.namespaces[ns]; ok && scope.baseline && !scope.baselined {
			scope.baselined = true
			s.namespaces[ns] = scope
		}
	}
	for _, key := range names {
		if keys, ok := s.names[key.Name]; ok {
			if scope, ok := keys[key]; ok && scope.baseline && !scope.baselined {
				scope.baselined = true
				keys[key] = scope
			}
		}
	}
	s.mu.Unlock()
}

func (s *kindStream) markSynced(version string) {
	s.mu.Lock()
	s.version = version
	s.synced = true
	s.everSynced = true
	s.historyLost = false
	s.lastSyncErr = ""
	s.mu.Unlock()
}

// recordSyncError keeps the most recent sync failure so the startup
// timeout can name the failing kind and endpoint instead of just the scope.
func (s *kindStream) recordSyncError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastSyncErr = err.Error()
	s.mu.Unlock()
}

func (s *kindStream) emitLookups(ctx context.Context) {
	s.mu.Lock()
	var keys []K8sKey
	for ns := range s.namespaces {
		keys = append(keys, K8sKey{GVK: s.gvk, Namespace: ns})
	}
	for _, byName := range s.names {
		for key := range byName {
			keys = append(keys, key)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(keys, compareKeys)
	for _, key := range keys {
		s.tracker.emit(ctx, lookupDone(key))
	}
}

// recordFailure emits one gap per tracked scope; a history-losing failure
// also invalidates the cursor so the next cycle performs a full relist.
func (s *kindStream) recordFailure(ctx context.Context, err error) {
	lost := apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || errors.Is(err, errInvalidEvent)
	s.mu.Lock()
	everSynced := s.everSynced
	if everSynced && lost {
		s.version = ""
		s.synced = false
		s.historyLost = true
	}
	var scopeKeys []K8sKey
	if everSynced {
		for ns := range s.namespaces {
			scopeKeys = append(scopeKeys, K8sKey{GVK: s.gvk, Namespace: ns})
		}
		for _, keys := range s.names {
			for key := range keys {
				scopeKeys = append(scopeKeys, key)
			}
		}
	}
	s.mu.Unlock()
	if !everSynced {
		return // startup must succeed; the readiness gate stays closed
	}
	slices.SortFunc(scopeKeys, compareKeys)
	for _, key := range scopeKeys {
		s.tracker.emit(ctx, Observation{
			Event: core.Event[K8sKey]{Type: core.EventGap, Key: key,
				Diagnostic: fmt.Sprintf("%v: %v", key, err), HistoryLost: lost},
			Scope: key,
		})
	}
}

// drain streams live events until the watch ends or a resync is requested.
func (s *kindStream) drain(ctx context.Context, stream watch.Interface) error {
	defer stream.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.kick:
			return errKick
		case event, open := <-stream.ResultChan():
			if !open {
				return nil // clean server-side timeout; re-watch from cursor
			}
			if event.Type == watch.Error {
				return apierrors.FromObject(event.Object)
			}
			if err := s.applyLive(ctx, event); err != nil {
				return err
			}
		}
	}
}

// applyLive advances the cursor on every frame before edge filtering, then
// emits observations for tracked scopes only.
func (s *kindStream) applyLive(ctx context.Context, event watch.Event) error {
	object, ok := objectMeta(event.Object)
	if !ok {
		return errInvalidEvent
	}
	rv := object.GetResourceVersion()
	if rv == "" {
		return errInvalidEvent
	}
	s.warnOpaqueVersion(rv)
	s.mu.Lock()
	current := s.version
	s.mu.Unlock()
	if olderVersion(rv, current) {
		if s.tracker.logger != nil {
			s.tracker.logger.Warn("inventory: dropped stale watch event", "kind", s.gvk.Kind, "incomingVersion", rv, "cursor", current)
		}
		return nil
	}
	if event.Type == watch.Bookmark {
		s.advance(rv)
		return nil
	}
	observed := s.project(object, event.Object)
	if observed.item.Key.Name == "" || observed.item.Key.UID == "" {
		return errInvalidEvent
	}
	scope, tracked := s.scopeFor(observed.item.Key)
	if tracked {
		var kind core.EventType
		switch event.Type {
		case watch.Added, watch.Modified:
			kind = core.EventUpsert
		case watch.Deleted:
			kind = core.EventDelete
		default:
			return nil
		}
		s.tracker.emit(ctx, resourceEvent(scope, kind, observed))
	}
	s.advance(rv)
	return nil
}

func (s *kindStream) advance(rv string) {
	s.mu.Lock()
	s.version = rv
	s.mu.Unlock()
}

// scopeFor picks the observation scope: collection keys for namespaced
// kinds, the registered key for tracked cluster-scoped names (exact UID
// first, then the UID-less registration, then the lowest sorted key), or
// the object's own key for the admit-all kinds. The stream lock is held
// through selection: registrations mutate the inner maps concurrently.
func (s *kindStream) scopeFor(key K8sKey) (K8sKey, bool) {
	if s.namespaced {
		s.mu.Lock()
		_, tracked := s.namespaces[key.Namespace]
		s.mu.Unlock()
		return K8sKey{GVK: s.gvk, Namespace: key.Namespace}, tracked
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := s.names[key.Name]
	if len(keys) == 0 {
		return key, false // lazy-GET kinds have no stream; unregistered events don't exist
	}
	registered := make([]K8sKey, 0, len(keys))
	for k := range keys {
		registered = append(registered, k)
	}
	slices.SortFunc(registered, compareKeys)
	var best K8sKey
	for _, k := range registered {
		if k.UID == key.UID {
			return k, true
		}
		if best == (K8sKey{}) {
			best = k
		}
		if k.UID == "" {
			best = k
		}
	}
	return best, true
}

func (s *kindStream) project(object metav1.Object, raw runtime.Object) observation {
	if !s.metadataMode {
		if item, ok := raw.(*unstructured.Unstructured); ok {
			return s.tracker.projectObservation(item)
		}
	}
	return s.tracker.projectMeta(s.gvk, object)
}

func (s *kindStream) openWatch(ctx context.Context, version string) (watch.Interface, error) {
	timeout := watchTimeout()
	return s.openStream(ctx, metav1.ListOptions{
		ResourceVersion: version, AllowWatchBookmarks: true, TimeoutSeconds: &timeout,
	})
}

func (s *kindStream) openStream(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if s.metadataMode {
		return s.meta.Watch(ctx, opts)
	}
	return s.resource.Watch(ctx, opts)
}

func (s *kindStream) warnOpaqueVersion(rv string) {
	if decimalVersion(rv) {
		return
	}
	s.mu.Lock()
	warn := !s.versionWarned
	s.versionWarned = true
	s.mu.Unlock()
	if warn && s.tracker.logger != nil {
		s.tracker.logger.Warn("inventory: non-decimal resourceVersion; ordering guard disabled", "kind", s.gvk.Kind, "rv", rv)
	}
}

func objectMeta(object runtime.Object) (metav1.Object, bool) {
	switch typed := object.(type) {
	case *unstructured.Unstructured:
		return typed, true
	case *metav1.PartialObjectMetadata:
		return typed, true
	}
	return nil, false
}
