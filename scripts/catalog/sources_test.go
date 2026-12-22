// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusServer answers with codes in order, repeating the last one.
func statusServer(t *testing.T, codes ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1)) - 1
		code := codes[min(n, len(codes)-1)]
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = w.Write([]byte("body"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestGetWithRetry(t *testing.T) {
	tests := []struct {
		name      string
		codes     []int
		wantCalls int32
		wantErr   bool
	}{
		{"ok at once", []int{200}, 1, false},
		{"a 5xx is tried again", []int{503, 200}, 2, false},
		{"a 429 is tried again", []int{429, 429, 200}, 3, false},
		{"a 404 is not tried again", []int{404, 200}, 1, true},
		{"gives up after the last attempt", []int{500}, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, calls := statusServer(t, tt.codes...)
			raw, err := getWithRetry(srv.URL, 3, 0)
			assert.Equal(t, tt.wantCalls, calls.Load())
			if tt.wantErr {
				assert.True(t, errorx.IsOfType(err, errorx.ExternalError), "%v", err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "body", string(raw))
		})
	}
}

func TestGetWithRetry_TransportError(t *testing.T) {
	srv, _ := statusServer(t, 200)
	url := srv.URL
	srv.Close()
	_, err := getWithRetry(url, 2, 0)
	assert.True(t, errorx.IsOfType(err, errorx.ExternalError), "%v", err)
}

func TestGetWithRetry_RejectsBadArguments(t *testing.T) {
	_, err := getWithRetry("http://example.invalid", 0, 0)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument))
	_, err = getWithRetry("http://example.invalid", 1, -1)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument))
}

func TestFetchSwagger_RejectsBadVersion(t *testing.T) {
	_, err := fetchSwagger("not-a-version")
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument))
}
