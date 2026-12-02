// Copyright 2026 The ChromiumOS Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "go.chromium.org/chromiumos/vm_tools/tremplin_proto"

	lxd "github.com/lxc/lxd/client"
	"github.com/lxc/lxd/shared/api"
	"google.golang.org/grpc"
)

type fakeCreateOperation struct {
	mu           sync.Mutex
	handler      func(api.Operation)
	onAddHandler func(func(api.Operation))
	addErr       error
	waitCh       chan error
	waitCalled   chan struct{}
	finishOnce   sync.Once
}

func newFakeCreateOperation() *fakeCreateOperation {
	return &fakeCreateOperation{
		waitCh:     make(chan error, 1),
		waitCalled: make(chan struct{}),
	}
}

func (f *fakeCreateOperation) AddHandler(fn func(api.Operation)) (*lxd.EventTarget, error) {
	if f.addErr != nil {
		return nil, f.addErr
	}
	f.mu.Lock()
	f.handler = fn
	cb := f.onAddHandler
	f.mu.Unlock()
	if cb != nil {
		cb(fn)
	}
	return &lxd.EventTarget{}, nil
}

func (f *fakeCreateOperation) Wait() error {
	close(f.waitCalled)
	return <-f.waitCh
}

func (f *fakeCreateOperation) emit(op api.Operation) {
	f.mu.Lock()
	fn := f.handler
	f.mu.Unlock()
	if fn != nil {
		fn(op)
	}
}

func (f *fakeCreateOperation) finish(err error) {
	f.finishOnce.Do(func() { f.waitCh <- err })
}

type fakeWaitOperation struct{ lxd.Operation }

func (f *fakeWaitOperation) Wait() error { return nil }

type fakeLXDServer struct {
	lxd.InstanceServer

	mu               sync.Mutex
	operations       []api.Operation
	getOperationsErr error
	getOpsCalls      atomic.Int32
	onGetOperations  func() ([]api.Operation, error)
	onGetMetadata    func(string) (*api.ImageMetadata, string, error)
	onUpdateMetadata func(string, api.ImageMetadata, string) error
	onRename         func(string, api.InstancePost) (lxd.Operation, error)
}

func (f *fakeLXDServer) GetOperations() ([]api.Operation, error) {
	f.getOpsCalls.Add(1)
	if f.onGetOperations != nil {
		return f.onGetOperations()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getOperationsErr != nil {
		return nil, f.getOperationsErr
	}
	return slices.Clone(f.operations), nil
}

func (f *fakeLXDServer) GetInstanceMetadata(name string) (*api.ImageMetadata, string, error) {
	if f.onGetMetadata != nil {
		return f.onGetMetadata(name)
	}
	return &api.ImageMetadata{Properties: map[string]string{}}, "etag", nil
}

func (f *fakeLXDServer) UpdateInstanceMetadata(name string, metadata api.ImageMetadata, etag string) error {
	if f.onUpdateMetadata != nil {
		return f.onUpdateMetadata(name, metadata, etag)
	}
	return nil
}

func (f *fakeLXDServer) RenameInstance(name string, instance api.InstancePost) (lxd.Operation, error) {
	if f.onRename != nil {
		return f.onRename(name, instance)
	}
	return &fakeWaitOperation{}, nil
}

type fakeTremplinListenerClient struct {
	pb.TremplinListenerClient

	mu      sync.Mutex
	updates []*pb.ContainerCreationProgress
	onCall  func(context.Context, *pb.ContainerCreationProgress) (*pb.EmptyMessage, error)
}

func (f *fakeTremplinListenerClient) UpdateCreateStatus(ctx context.Context, req *pb.ContainerCreationProgress, _ ...grpc.CallOption) (*pb.EmptyMessage, error) {
	f.mu.Lock()
	f.updates = append(f.updates, req)
	cb := f.onCall
	f.mu.Unlock()
	if cb != nil {
		return cb(ctx, req)
	}
	return &pb.EmptyMessage{}, nil
}

func (f *fakeTremplinListenerClient) snapshot() []*pb.ContainerCreationProgress {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.updates)
}

func newCreateOpEvent(status string, code api.StatusCode, meta map[string]any, errStr string) api.Operation {
	return api.Operation{
		Status:     status,
		StatusCode: code,
		Err:        errStr,
		Resources:  map[string][]string{"containers": {"/1.0/containers/" + createContainerName}},
		Metadata:   meta,
	}
}

func TestIsCreateUnpacking(t *testing.T) {
	tests := []struct {
		name string
		op   api.Operation
		want bool
	}{
		{
			name: "unpack_progress_key",
			op:   api.Operation{StatusCode: api.Running, Metadata: map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}},
			want: true,
		},
		{
			name: "progress_stage_unpack",
			op:   api.Operation{StatusCode: api.Running, Metadata: map[string]any{"progress": map[string]any{"stage": "create_instance_from_image_unpack"}}},
			want: true,
		},
		{
			name: "download_progress_only",
			op:   api.Operation{StatusCode: api.Running, Metadata: map[string]any{"download_progress": "rootfs: 42% (10.0MB/s)"}},
			want: false,
		},
		{
			name: "download_progress_takes_precedence",
			op: api.Operation{
				StatusCode: api.Running,
				Metadata: map[string]any{
					"download_progress":                          "rootfs: 99% (10.0MB/s)",
					"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)",
				},
			},
			want: false,
		},
		{
			name: "nil_metadata",
			op:   api.Operation{StatusCode: api.Running},
			want: false,
		},
		{
			name: "other_progress_stage",
			op:   api.Operation{StatusCode: api.Running, Metadata: map[string]any{"progress": map[string]any{"stage": "create_image_from_container_pack"}}},
			want: false,
		},
		{
			name: "non_running_status",
			op:   api.Operation{StatusCode: api.Success, Metadata: map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}},
			want: false,
		},
		{
			name: "unrelated_metadata",
			op:   api.Operation{StatusCode: api.Running, Metadata: map[string]any{"progress": "unexpected_type"}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCreateUnpacking(tc.op); got != tc.want {
				t.Errorf("isCreateUnpacking(%+v) = %v, want %v", tc.op, got, tc.want)
			}
		})
	}
}

func TestIsCreateOpUnpacking(t *testing.T) {
	unpackMeta := map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}
	downloadMeta := map[string]any{"download_progress": "rootfs: 50% (10.0MB/s)"}
	createResources := map[string][]string{"containers": {"/1.0/containers/" + createContainerName}}
	instanceResources := map[string][]string{"instances": {"/1.0/instances/" + createContainerName}}

	tests := []struct {
		name string
		lxd  lxd.InstanceServer
		want bool
	}{
		{
			name: "matching_container_unpacking",
			lxd:  &fakeLXDServer{operations: []api.Operation{{StatusCode: api.Running, Resources: createResources, Metadata: unpackMeta}}},
			want: true,
		},
		{
			name: "matching_instance_unpacking",
			lxd:  &fakeLXDServer{operations: []api.Operation{{StatusCode: api.Running, Resources: instanceResources, Metadata: unpackMeta}}},
			want: true,
		},
		{
			name: "other_container_and_malformed_resource",
			lxd: &fakeLXDServer{operations: []api.Operation{{
				StatusCode: api.Running,
				Resources:  map[string][]string{"containers": {"/1.0/containers/other", "bad-path"}},
				Metadata:   unpackMeta,
			}}},
			want: false,
		},
		{
			name: "matching_container_downloading",
			lxd:  &fakeLXDServer{operations: []api.Operation{{StatusCode: api.Running, Resources: createResources, Metadata: downloadMeta}}},
			want: false,
		},
		{name: "get_operations_error", lxd: &fakeLXDServer{getOperationsErr: errors.New("lxd unavailable")}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &tremplinServer{lxd: tc.lxd}
			if got := s.isCreateOpUnpacking(); got != tc.want {
				t.Errorf("isCreateOpUnpacking() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatchCreateOperationDownloadUnpackFailure(t *testing.T) {
	unpackMeta := map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}
	inHeartbeat := make(chan struct{})
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	fakeLXD := &fakeLXDServer{}
	client := &fakeTremplinListenerClient{
		onCall: func(ctx context.Context, req *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
			if req.Status == pb.ContainerCreationProgress_DOWNLOADING && req.DownloadProgress == 100 {
				close(inHeartbeat)
				<-ctx.Done()
				record("heartbeat_canceled")
				return nil, ctx.Err()
			}
			record(req.Status.String())
			return &pb.EmptyMessage{}, nil
		},
	}
	s := &tremplinServer{lxd: fakeLXD, listenerClient: client}
	op := newFakeCreateOperation()
	// Emit download progress during AddHandler so seenEvent is set before the
	// first tick fires.
	op.onAddHandler = func(fn func(api.Operation)) {
		fn(newCreateOpEvent("Running", api.Running, map[string]any{"download_progress": "rootfs: 42% (10.0MB/s)"}, ""))
	}
	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	t.Cleanup(func() {
		op.finish(nil)
		<-done
	})

	// Download progress must forward without starting heartbeats or polling LXD.
	select {
	case <-inHeartbeat:
		t.Fatal("unpack heartbeat started during download_progress")
	case <-time.After(30 * time.Millisecond):
	}
	if got := fakeLXD.getOpsCalls.Load(); got != 0 {
		t.Fatalf("GetOperations called %d times after first event, want 0", got)
	}
	updates := client.snapshot()
	if len(updates) != 1 || updates[0].Status != pb.ContainerCreationProgress_DOWNLOADING || updates[0].DownloadProgress != 42 {
		t.Fatalf("updates after download progress = %+v, want 1 DOWNLOADING(42)", updates)
	}

	// Entering unpack starts heartbeats; Failure must drain them before FAILED.
	op.emit(newCreateOpEvent("Running", api.Running, unpackMeta, ""))
	select {
	case <-inHeartbeat:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for unpack heartbeat")
	}
	op.emit(newCreateOpEvent("Failure", api.Failure, nil, "unpack failed"))

	mu.Lock()
	gotEvents := slices.Clone(events)
	mu.Unlock()
	wantEvents := []string{"DOWNLOADING", "heartbeat_canceled", "FAILED"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("event order = %v, want %v", gotEvents, wantEvents)
	}
	updates = client.snapshot()
	if last := updates[len(updates)-1]; last.FailureReason != "unpack failed" {
		t.Fatalf("last FailureReason = %q, want %q", last.FailureReason, "unpack failed")
	}
}

func TestWatchCreateOperationSuccessStopsHeartbeatBeforeMetadataAndRename(t *testing.T) {
	tests := []struct {
		name       string
		updateErr  error
		renameErr  error
		wantEvents []string
	}{
		{
			name:       "success",
			wantEvents: []string{"heartbeat_canceled", "get_meta", "update_meta", "rename", "CREATED"},
		},
		{
			name:       "set_metadata_error",
			updateErr:  errors.New("metadata write failed"),
			wantEvents: []string{"heartbeat_canceled", "get_meta", "update_meta", "FAILED"},
		},
		{
			name:       "rename_error",
			renameErr:  errors.New("rename failed"),
			wantEvents: []string{"heartbeat_canceled", "get_meta", "update_meta", "rename", "FAILED"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inHeartbeat := make(chan struct{})
			var mu sync.Mutex
			var events []string
			record := func(e string) {
				mu.Lock()
				events = append(events, e)
				mu.Unlock()
			}

			fakeLXD := &fakeLXDServer{
				onGetMetadata: func(name string) (*api.ImageMetadata, string, error) {
					if name != createContainerName {
						t.Errorf("GetInstanceMetadata(%q), want %q", name, createContainerName)
					}
					record("get_meta")
					return &api.ImageMetadata{Properties: map[string]string{}}, "etag", nil
				},
				onUpdateMetadata: func(name string, metadata api.ImageMetadata, _ string) error {
					if name != createContainerName || metadata.Properties[tremplinCreatedKey] != "true" {
						t.Errorf("UpdateInstanceMetadata(%q, %+v), want %q with %s=true", name, metadata.Properties, createContainerName, tremplinCreatedKey)
					}
					record("update_meta")
					return tc.updateErr
				},
				onRename: func(oldName string, post api.InstancePost) (lxd.Operation, error) {
					if oldName != createContainerName || post.Name != "penguin" {
						t.Errorf("RenameInstance(%q, %q), want (%q, %q)", oldName, post.Name, createContainerName, "penguin")
					}
					record("rename")
					if tc.renameErr != nil {
						return nil, tc.renameErr
					}
					return &fakeWaitOperation{}, nil
				},
			}
			client := &fakeTremplinListenerClient{
				onCall: func(ctx context.Context, req *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
					if req.Status == pb.ContainerCreationProgress_DOWNLOADING && req.DownloadProgress == 100 {
						close(inHeartbeat)
						<-ctx.Done()
						record("heartbeat_canceled")
						return nil, ctx.Err()
					}
					record(req.Status.String())
					return &pb.EmptyMessage{}, nil
				},
			}
			s := &tremplinServer{lxd: fakeLXD, listenerClient: client}
			op := newFakeCreateOperation()
			done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
			if err != nil {
				t.Fatalf("watchCreateOperation failed: %v", err)
			}
			t.Cleanup(func() {
				op.finish(nil)
				<-done
			})

			op.emit(newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, ""))
			select {
			case <-inHeartbeat:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for unpack heartbeat")
			}
			op.emit(newCreateOpEvent("Success", api.Success, nil, ""))

			mu.Lock()
			gotEvents := slices.Clone(events)
			mu.Unlock()
			if !slices.Equal(gotEvents, tc.wantEvents) {
				t.Fatalf("event order = %v, want %v", gotEvents, tc.wantEvents)
			}
		})
	}
}

func TestWatchCreateOperationTerminalStatusesStopHeartbeat(t *testing.T) {
	tests := []struct {
		name       string
		event      api.Operation
		wantEvents []string
	}{
		{
			name:       "cancelled",
			event:      newCreateOpEvent("Cancelled", api.Cancelled, nil, "canceled by user"),
			wantEvents: []string{"heartbeat_canceled", "FAILED"},
		},
		{
			name:       "unknown_status",
			event:      newCreateOpEvent("Weird", api.StatusCode(999), nil, ""),
			wantEvents: []string{"heartbeat_canceled", "UNKNOWN"},
		},
		{
			name:       "failure_without_containers",
			event:      api.Operation{Status: "Failure", StatusCode: api.Failure, Err: "missing resource"},
			wantEvents: []string{"heartbeat_canceled"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inHeartbeat := make(chan struct{})
			var mu sync.Mutex
			var events []string
			record := func(e string) {
				mu.Lock()
				events = append(events, e)
				mu.Unlock()
			}

			client := &fakeTremplinListenerClient{
				onCall: func(ctx context.Context, req *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
					if req.Status == pb.ContainerCreationProgress_DOWNLOADING && req.DownloadProgress == 100 {
						close(inHeartbeat)
						<-ctx.Done()
						record("heartbeat_canceled")
						return nil, ctx.Err()
					}
					record(req.Status.String())
					return &pb.EmptyMessage{}, nil
				},
			}
			s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
			op := newFakeCreateOperation()
			done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
			if err != nil {
				t.Fatalf("watchCreateOperation failed: %v", err)
			}
			t.Cleanup(func() {
				op.finish(nil)
				<-done
			})

			op.emit(newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, ""))
			select {
			case <-inHeartbeat:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for unpack heartbeat")
			}
			op.emit(tc.event)

			mu.Lock()
			gotEvents := slices.Clone(events)
			mu.Unlock()
			if !slices.Equal(gotEvents, tc.wantEvents) {
				t.Fatalf("event order = %v, want %v", gotEvents, tc.wantEvents)
			}
		})
	}
}

func TestWatchCreateOperationTransientHeartbeatErrorContinues(t *testing.T) {
	var calls atomic.Int32
	twoSent := make(chan struct{})
	client := &fakeTremplinListenerClient{
		onCall: func(_ context.Context, _ *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
			n := calls.Add(1)
			if n == 1 {
				return nil, errors.New("transient rpc error")
			}
			if n == 2 {
				close(twoSent)
			}
			return &pb.EmptyMessage{}, nil
		},
	}
	s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
	op := newFakeCreateOperation()
	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	t.Cleanup(func() {
		op.finish(nil)
		<-done
	})

	op.emit(newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, ""))
	select {
	case <-twoSent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for heartbeat after transient RPC error")
	}
}

func TestWatchCreateOperationHeartbeatStopsAtTimeout(t *testing.T) {
	unpackEvent := newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, "")

	t.Run("cancels_in_flight_send", func(t *testing.T) {
		timedOut := make(chan struct{})
		client := &fakeTremplinListenerClient{
			onCall: func(ctx context.Context, _ *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					close(timedOut)
				}
				return nil, ctx.Err()
			},
		}
		s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
		op := newFakeCreateOperation()
		done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 50*time.Millisecond)
		if err != nil {
			t.Fatalf("watchCreateOperation failed: %v", err)
		}
		t.Cleanup(func() {
			op.finish(nil)
			<-done
		})

		op.emit(unpackEvent)
		select {
		case <-timedOut:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for unpack heartbeat deadline")
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("heartbeat goroutine did not exit after deadline")
		}
	})

	t.Run("stops_subsequent_ticks", func(t *testing.T) {
		var calls atomic.Int32
		twoSent := make(chan struct{})
		client := &fakeTremplinListenerClient{
			onCall: func(_ context.Context, _ *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
				if calls.Add(1) == 2 {
					close(twoSent)
				}
				return &pb.EmptyMessage{}, nil
			},
		}
		s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
		op := newFakeCreateOperation()
		done, err := s.watchCreateOperation(op, "penguin", 2*time.Millisecond, 200*time.Millisecond)
		if err != nil {
			t.Fatalf("watchCreateOperation failed: %v", err)
		}
		t.Cleanup(func() {
			op.finish(nil)
			<-done
		})

		op.emit(unpackEvent)
		select {
		case <-twoSent:
		case <-done:
			t.Fatalf("heartbeat goroutine exited after %d sends, want >= 2", len(client.snapshot()))
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 2 heartbeats")
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("heartbeat goroutine did not exit after timeout")
		}
	})
}

func TestWatchCreateOperationStopDoesNotBlockOnStalledGetOperations(t *testing.T) {
	inGetOps := make(chan struct{})
	releaseGetOps := make(chan struct{})
	var getOpsOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseGetOps) }) }

	unpackOp := newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, "")
	fakeLXD := &fakeLXDServer{
		onGetOperations: func() ([]api.Operation, error) {
			getOpsOnce.Do(func() { close(inGetOps) })
			<-releaseGetOps
			return []api.Operation{unpackOp}, nil
		},
	}
	client := &fakeTremplinListenerClient{}
	s := &tremplinServer{lxd: fakeLXD, listenerClient: client}
	op := newFakeCreateOperation()
	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	t.Cleanup(func() {
		release()
		op.finish(nil)
		<-done
	})

	select {
	case <-inGetOps:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for GetOperations call")
	}

	op.emit(newCreateOpEvent("Failure", api.Failure, nil, "create failed"))
	updates := client.snapshot()
	if len(updates) != 1 || updates[0].Status != pb.ContainerCreationProgress_FAILED {
		t.Fatalf("updates = %+v, want 1 FAILED update", updates)
	}

	release()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat goroutine did not exit after GetOperations unblocked")
	}
	if updates := client.snapshot(); len(updates) != 1 {
		t.Fatalf("updates after GetOperations unblocked = %+v, want no stray heartbeat", updates)
	}
}

func TestWatchCreateOperationSyncTerminalInAddHandler(t *testing.T) {
	client := &fakeTremplinListenerClient{}
	s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
	op := newFakeCreateOperation()
	op.onAddHandler = func(fn func(api.Operation)) {
		fn(newCreateOpEvent("Failure", api.Failure, nil, "already failed"))
	}

	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("done channel not closed after synchronous terminal event")
	}
	select {
	case <-op.waitCalled:
		t.Fatal("op.Wait must not be called after synchronous terminal event")
	default:
	}
	updates := client.snapshot()
	if len(updates) != 1 || updates[0].Status != pb.ContainerCreationProgress_FAILED {
		t.Fatalf("updates = %+v, want 1 FAILED update", updates)
	}
}

func TestWatchCreateOperationStopsHeartbeatOnDisconnect(t *testing.T) {
	inHeartbeat := make(chan struct{})
	canceled := make(chan struct{})
	client := &fakeTremplinListenerClient{
		onCall: func(ctx context.Context, _ *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
			close(inHeartbeat)
			<-ctx.Done()
			close(canceled)
			return nil, ctx.Err()
		},
	}
	s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: client}
	op := newFakeCreateOperation()
	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	t.Cleanup(func() {
		op.finish(nil)
		<-done
	})

	op.emit(newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, ""))
	select {
	case <-inHeartbeat:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for unpack heartbeat")
	}

	op.finish(errors.New("websocket disconnected"))
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat was not stopped after op.Wait returned")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat goroutine did not exit after disconnect")
	}
}

func TestWatchCreateOperationAlreadyUnpackingBeforeAddHandler(t *testing.T) {
	unpackOp := newCreateOpEvent("Running", api.Running, map[string]any{"create_instance_from_image_unpack_progress": "Unpack: 100% (1.0MB/s)"}, "")
	heartbeatCh := make(chan *pb.ContainerCreationProgress, 1)
	client := &fakeTremplinListenerClient{
		onCall: func(_ context.Context, req *pb.ContainerCreationProgress) (*pb.EmptyMessage, error) {
			select {
			case heartbeatCh <- req:
			default:
			}
			return &pb.EmptyMessage{}, nil
		},
	}
	s := &tremplinServer{
		lxd:            &fakeLXDServer{operations: []api.Operation{unpackOp}},
		listenerClient: client,
	}
	op := newFakeCreateOperation()
	done, err := s.watchCreateOperation(op, "penguin", 5*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("watchCreateOperation failed: %v", err)
	}
	t.Cleanup(func() {
		op.finish(nil)
		<-done
	})

	select {
	case req := <-heartbeatCh:
		if req.Status != pb.ContainerCreationProgress_DOWNLOADING || req.DownloadProgress != 100 || req.ContainerName != "penguin" {
			t.Fatalf("heartbeat = %+v, want DOWNLOADING(100) for penguin", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for unpack heartbeat")
	}
}

func TestWatchCreateOperationAddHandlerError(t *testing.T) {
	s := &tremplinServer{lxd: &fakeLXDServer{}, listenerClient: &fakeTremplinListenerClient{}}
	op := newFakeCreateOperation()
	op.addErr = errors.New("boom")

	if _, err := s.watchCreateOperation(op, "penguin", 10*time.Millisecond, 5*time.Second); !errors.Is(err, op.addErr) {
		t.Fatalf("watchCreateOperation(...) = %v, want %v", err, op.addErr)
	}
	select {
	case <-op.waitCalled:
		t.Fatal("op.Wait must not be called when AddHandler fails")
	default:
	}
}
