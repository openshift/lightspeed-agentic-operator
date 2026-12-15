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
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransient(tc.err); got != tc.want {
				t.Errorf("isTransient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRetryTransient(t *testing.T) {
	origBackoff := retryBackoff
	retryBackoff = time.Millisecond
	t.Cleanup(func() { retryBackoff = origBackoff })

	t.Run("transient error recovers on retry", func(t *testing.T) {
		calls := 0
		err := retryTransient(context.Background(), "test-op", func() error {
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
		err := retryTransient(context.Background(), "test-op", func() error {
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
		err := retryTransient(context.Background(), "test-op", func() error {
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
}
