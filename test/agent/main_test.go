package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
)

// tlsHandshakeTimeoutErr mirrors net/http's internal tlsHandshakeTimeoutError
// ("net/http: TLS handshake timeout"): a net.Error with Timeout() == true.
type tlsHandshakeTimeoutErr struct{}

func (tlsHandshakeTimeoutErr) Error() string   { return "net/http: TLS handshake timeout" }
func (tlsHandshakeTimeoutErr) Timeout() bool   { return true }
func (tlsHandshakeTimeoutErr) Temporary() bool { return true }

func TestIsTransient(t *testing.T) {
	gr := schema.GroupResource{Group: "agentic.openshift.io", Resource: "analysisresults"}
	testCases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("some plain failure"), false},
		{"EOF", io.EOF, true},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"connection reset", syscall.ECONNRESET, true},
		{"connection refused", syscall.ECONNREFUSED, true},
		{"broken pipe", syscall.EPIPE, true},
		{"host unreachable", syscall.EHOSTUNREACH, true},
		{"net unreachable", syscall.ENETUNREACH, true},
		{"TLS handshake timeout", tlsHandshakeTimeoutErr{}, true},
		{
			"url error wrapping TLS handshake timeout",
			&url.Error{Op: "Get", URL: "https://172.31.0.1:443/api", Err: tlsHandshakeTimeoutErr{}},
			true,
		},
		{
			"dial deadline exceeded",
			&net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded},
			true,
		},
		{
			"context deadline exceeded",
			&url.Error{Op: "Get", URL: "https://172.31.0.1:443/api", Err: context.DeadlineExceeded},
			true,
		},
		{
			"url error wrapping non-timeout error (x509 style)",
			&url.Error{Op: "Get", URL: "https://172.31.0.1:443/api", Err: errors.New("x509: certificate signed by unknown authority")},
			false,
		},
		{
			"wrapped connection reset",
			&url.Error{Op: "Get", URL: "https://172.31.0.1:443/api", Err: &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}},
			true,
		},
		{"API forbidden is not transient", apierrors.NewForbidden(gr, "e2e-x", nil), false},
		{"API already exists is not transient", apierrors.NewAlreadyExists(gr, "e2e-x"), false},
		{"API conflict is not transient (isTransient must not retry a stale object)", apierrors.NewConflict(gr, "e2e-x", errors.New("object modified")), false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransient(tc.err); got != tc.want {
				t.Errorf("isTransient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRetryOnError(t *testing.T) {
	origBackoff := retryBackoff
	retryBackoff = time.Millisecond
	t.Cleanup(func() { retryBackoff = origBackoff })

	t.Run("transient error recovers on retry", func(t *testing.T) {
		calls := 0
		err := retryOnError(context.Background(), "test-op", isTransient, func() error {
			calls++
			if calls < 3 {
				return tlsHandshakeTimeoutErr{}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if calls != 3 {
			t.Errorf("expected 3 calls, got %d", calls)
		}
	})

	t.Run("non-transient error fails fast", func(t *testing.T) {
		calls := 0
		wantErr := errors.New("definitive failure")
		err := retryOnError(context.Background(), "test-op", isTransient, func() error {
			calls++
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, err)
		}
		if calls != 1 {
			t.Errorf("expected 1 call, got %d", calls)
		}
	})

	t.Run("transient errors exhaust attempts", func(t *testing.T) {
		calls := 0
		err := retryOnError(context.Background(), "test-op", isTransient, func() error {
			calls++
			return tlsHandshakeTimeoutErr{}
		})
		if err == nil {
			t.Fatal("expected error after exhausting attempts, got nil")
		}
		if calls != retryAttempts {
			t.Errorf("expected %d calls, got %d", retryAttempts, calls)
		}
	})

	t.Run("custom retryable retries conflict", func(t *testing.T) {
		gr := schema.GroupResource{Group: "agentic.openshift.io", Resource: "analysisresults"}
		conflict := apierrors.NewConflict(gr, "e2e-x", errors.New("object modified"))
		retryable := func(err error) bool { return isTransient(err) || apierrors.IsConflict(err) }
		calls := 0
		err := retryOnError(context.Background(), "test-op", retryable, func() error {
			calls++
			if calls < 2 {
				return conflict
			}
			return nil
		})
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}
		if calls != 2 {
			t.Errorf("expected 2 calls, got %d", calls)
		}
	})

	t.Run("cancelled context stops the retry loop", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		err := retryOnError(ctx, "test-op", isTransient, func() error {
			calls++
			return tlsHandshakeTimeoutErr{}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if calls != 1 {
			t.Errorf("expected 1 call, got %d", calls)
		}
	})
}

func TestControllerOwnerUID(t *testing.T) {
	controller := true
	obj := &agenticv1alpha1.AnalysisResult{}
	obj.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "agentic.openshift.io/v1alpha1",
		Kind:       "AgenticRun",
		Name:       "e2e-run",
		UID:        "run-uid",
		Controller: &controller,
	}}
	if got := controllerOwnerUID(obj); got != "run-uid" {
		t.Errorf("controllerOwnerUID = %q, want run-uid", got)
	}
	obj.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "agentic.openshift.io/v1alpha1",
		Kind:       "AgenticRun",
		Name:       "e2e-run",
		UID:        "run-uid",
	}}
	if got := controllerOwnerUID(obj); got != "" {
		t.Errorf("controllerOwnerUID without controller flag = %q, want empty", got)
	}
}

// ---------------------------------------------------------------------------
// createResultCR / updateResultStatus against a fake client
// ---------------------------------------------------------------------------

// flakyClient wraps a fake client, returning queued errors before delegating,
// to simulate pod→API-server network blips mid-operation.
type flakyClient struct {
	client.Client
	createErrs []error
	getErrs    []error
	statusErrs []error
}

func (f *flakyClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]
		return err
	}
	return f.Client.Create(ctx, obj, opts...)
}

func (f *flakyClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if len(f.getErrs) > 0 {
		err := f.getErrs[0]
		f.getErrs = f.getErrs[1:]
		return err
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

type flakyStatusWriter struct {
	f *flakyClient
	client.SubResourceWriter
}

func (f *flakyClient) Status() client.SubResourceWriter {
	return &flakyStatusWriter{f: f, SubResourceWriter: f.Client.Status()}
}

func (s *flakyStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if len(s.f.statusErrs) > 0 {
		err := s.f.statusErrs[0]
		s.f.statusErrs = s.f.statusErrs[1:]
		return err
	}
	return s.SubResourceWriter.Update(ctx, obj, opts...)
}

func agentTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := scheme.Scheme
	utilruntime.Must(agenticv1alpha1.AddToScheme(s))
	return s
}

// newAnalysisResultCR mimics the template unmarshal: apiVersion/kind metadata
// plus the controller owner reference of the owning AgenticRun.
func newAnalysisResultCR(name, ownerUID string) *agenticv1alpha1.AnalysisResult {
	controller := true
	return &agenticv1alpha1.AnalysisResult{
		TypeMeta: metav1.TypeMeta{APIVersion: "agentic.openshift.io/v1alpha1", Kind: "AnalysisResult"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "openshift-lightspeed",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "agentic.openshift.io/v1alpha1",
				Kind:       "AgenticRun",
				Name:       "e2e-run",
				UID:        types.UID(ownerUID),
				Controller: &controller,
			}},
		},
	}
}

func applyAnalysisStatus(o client.Object) {
	setStatus(o, "default", mockFlags{})
}

func shortenRetryTiming(t *testing.T) {
	t.Helper()
	origBackoff, origTimeout := retryBackoff, requestTimeout
	retryBackoff, requestTimeout = time.Millisecond, time.Second
	t.Cleanup(func() { retryBackoff, requestTimeout = origBackoff, origTimeout })
}

func TestCreateResultCR(t *testing.T) {
	shortenRetryTiming(t)

	newFake := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(agentTestScheme(t)).
			WithObjects(objs...).
			WithStatusSubresource(&agenticv1alpha1.AnalysisResult{}).
			Build()
	}

	t.Run("clean create", func(t *testing.T) {
		fc := newFake()
		obj, err := createResultCR(context.Background(), fc, newAnalysisResultCR("e2e-run-analysis-1", "run-uid"))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(obj), &got); err != nil {
			t.Fatalf("get created: %v", err)
		}
		if got.Name != "e2e-run-analysis-1" {
			t.Errorf("server object name = %q", got.Name)
		}
	})

	t.Run("transient errors are retried", func(t *testing.T) {
		fc := &flakyClient{
			Client:     newFake(),
			createErrs: []error{tlsHandshakeTimeoutErr{}, tlsHandshakeTimeoutErr{}},
		}
		obj, err := createResultCR(context.Background(), fc, newAnalysisResultCR("e2e-run-analysis-1", "run-uid"))
		if err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(obj), &got); err != nil {
			t.Fatalf("get created: %v", err)
		}
		if got.Name != "e2e-run-analysis-1" {
			t.Errorf("server object name = %q", got.Name)
		}
	})

	t.Run("adopts existing object from the same run", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		fc := newFake(existing.DeepCopy())
		obj, err := createResultCR(context.Background(), fc, newAnalysisResultCR("e2e-run-analysis-1", "run-uid"))
		if err != nil {
			t.Fatalf("expected adoption, got %v", err)
		}
		// The adopted object must carry the server's resourceVersion so the
		// status update does not conflict.
		var serverCopy agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(obj), &serverCopy); err != nil {
			t.Fatalf("get: %v", err)
		}
		adopted, ok := obj.(*agenticv1alpha1.AnalysisResult)
		if !ok {
			t.Fatalf("returned object has type %T", obj)
		}
		if adopted.ResourceVersion != serverCopy.ResourceVersion {
			t.Errorf("adopted RV %q != server RV %q", adopted.ResourceVersion, serverCopy.ResourceVersion)
		}
		if controllerOwnerUID(adopted) != "run-uid" {
			t.Errorf("adopted owner UID = %q", controllerOwnerUID(adopted))
		}
	})

	t.Run("name collision with another run fails fast and leaves the existing Result untouched", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "other-run-uid")
		fc := newFake(existing.DeepCopy())
		_, err := createResultCR(context.Background(), fc, newAnalysisResultCR("e2e-run-analysis-1", "run-uid"))
		if !apierrors.IsAlreadyExists(err) {
			t.Fatalf("expected AlreadyExists, got %v", err)
		}
		var serverCopy agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKey{Namespace: "openshift-lightspeed", Name: "e2e-run-analysis-1"}, &serverCopy); err != nil {
			t.Fatalf("get: %v", err)
		}
		if controllerOwnerUID(&serverCopy) != "other-run-uid" {
			t.Errorf("existing object owner UID changed: %q", controllerOwnerUID(&serverCopy))
		}
		if serverCopy.Status.Diagnosis.Summary != "" {
			t.Errorf("existing object status was modified: %+v", serverCopy.Status.Diagnosis)
		}
	})

	t.Run("transient error during the adoption Get is retried", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		fc := &flakyClient{
			Client:  newFake(existing.DeepCopy()),
			getErrs: []error{tlsHandshakeTimeoutErr{}},
		}
		obj, err := createResultCR(context.Background(), fc, newAnalysisResultCR("e2e-run-analysis-1", "run-uid"))
		if err != nil {
			t.Fatalf("expected adoption after retry, got %v", err)
		}
		var serverCopy agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(obj), &serverCopy); err != nil {
			t.Fatalf("get: %v", err)
		}
		if adopted, ok := obj.(*agenticv1alpha1.AnalysisResult); !ok || adopted.ResourceVersion != serverCopy.ResourceVersion {
			t.Errorf("adopted object does not carry the server resourceVersion: %+v", obj)
		}
	})
}

func TestUpdateResultStatus(t *testing.T) {
	shortenRetryTiming(t)

	t.Run("clean update applies the intended status", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		fc := fake.NewClientBuilder().
			WithScheme(agentTestScheme(t)).
			WithObjects(existing.DeepCopy()).
			WithStatusSubresource(&agenticv1alpha1.AnalysisResult{}).
			Build()
		if err := updateResultStatus(context.Background(), fc, existing, applyAnalysisStatus); err != nil {
			t.Fatalf("update status: %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(existing), &got); err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Status.Diagnosis.Summary != "mock diagnosis" {
			t.Errorf("status not applied, diagnosis = %+v", got.Status.Diagnosis)
		}
		if len(got.Status.Conditions) == 0 || got.Status.Conditions[0].Type != "Completed" {
			t.Errorf("Completed condition missing: %+v", got.Status.Conditions)
		}
	})

	t.Run("transient errors are retried", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		fc := &flakyClient{
			Client: fake.NewClientBuilder().
				WithScheme(agentTestScheme(t)).
				WithObjects(existing.DeepCopy()).
				WithStatusSubresource(&agenticv1alpha1.AnalysisResult{}).
				Build(),
			statusErrs: []error{tlsHandshakeTimeoutErr{}, tlsHandshakeTimeoutErr{}},
		}
		if err := updateResultStatus(context.Background(), fc, existing, applyAnalysisStatus); err != nil {
			t.Fatalf("expected success after retries, got %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(existing), &got); err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Status.Diagnosis.Summary != "mock diagnosis" {
			t.Errorf("status not applied, diagnosis = %+v", got.Status.Diagnosis)
		}
	})

	t.Run("conflict (committed write, lost response) refreshes and replays on the fresh object", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		fc := fake.NewClientBuilder().
			WithScheme(agentTestScheme(t)).
			WithObjects(existing.DeepCopy()).
			WithStatusSubresource(&agenticv1alpha1.AnalysisResult{}).
			Build()

		// Stale copy: resourceVersion from before the server object is bumped.
		stale := existing.DeepCopy()

		// Bump the server resourceVersion so the first update with the stale
		// copy conflicts — as it would after a committed write whose response
		// was lost in a network blip.
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(existing), existing); err != nil {
			t.Fatalf("get: %v", err)
		}
		existing.Annotations = map[string]string{"bumped": "true"}
		if err := fc.Update(context.Background(), existing); err != nil {
			t.Fatalf("bump RV: %v", err)
		}

		if err := updateResultStatus(context.Background(), fc, stale, applyAnalysisStatus); err != nil {
			t.Fatalf("expected refresh-and-replay to succeed, got %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := fc.Get(context.Background(), client.ObjectKeyFromObject(stale), &got); err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Status.Diagnosis.Summary != "mock diagnosis" {
			t.Errorf("status not applied on fresh object, diagnosis = %+v", got.Status.Diagnosis)
		}
		if got.Annotations["bumped"] != "true" {
			t.Errorf("annotation from the concurrent write was lost: %+v", got.Annotations)
		}
	})

	t.Run("conflict refresh retries when the refetch blips", func(t *testing.T) {
		existing := newAnalysisResultCR("e2e-run-analysis-1", "run-uid")
		inner := fake.NewClientBuilder().
			WithScheme(agentTestScheme(t)).
			WithObjects(existing.DeepCopy()).
			WithStatusSubresource(&agenticv1alpha1.AnalysisResult{}).
			Build()
		fc := &flakyClient{Client: inner, getErrs: []error{tlsHandshakeTimeoutErr{}}}

		// Bump the server resourceVersion via the inner client so the injected
		// blip stays queued for the refetch inside the conflict path.
		if err := inner.Get(context.Background(), client.ObjectKeyFromObject(existing), existing); err != nil {
			t.Fatalf("get: %v", err)
		}
		// Stale copy from before the bump forces a conflict on the first update.
		stale := existing.DeepCopy()
		existing.Annotations = map[string]string{"bumped": "true"}
		if err := inner.Update(context.Background(), existing); err != nil {
			t.Fatalf("bump RV: %v", err)
		}

		if err := updateResultStatus(context.Background(), fc, stale, applyAnalysisStatus); err != nil {
			t.Fatalf("expected refresh-and-replay to succeed, got %v", err)
		}
		var got agenticv1alpha1.AnalysisResult
		if err := inner.Get(context.Background(), client.ObjectKeyFromObject(stale), &got); err != nil {
			t.Fatalf("get: %v", err)
		}
		if got.Status.Diagnosis.Summary != "mock diagnosis" {
			t.Errorf("status not applied after transient refetch, diagnosis = %+v", got.Status.Diagnosis)
		}
	})
}
