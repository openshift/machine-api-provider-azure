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

package azure

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/go-autorest/autorest"
)

func TestIsTooManyRequests(t *testing.T) {
	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			name:     "generic error",
			err:      errors.New("something failed"),
			expected: false,
		},
		{
			name: "azcore 429 error",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
			},
			expected: true,
		},
		{
			name: "wrapped azcore 429 error",
			err: fmt.Errorf("failed to get vm: %w", &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
			}),
			expected: true,
		},
		{
			name: "azcore 500 error",
			err: &azcore.ResponseError{
				StatusCode: http.StatusInternalServerError,
			},
			expected: false,
		},
		{
			name: "autorest 429 error",
			err: autorest.DetailedError{
				StatusCode: http.StatusTooManyRequests,
			},
			expected: true,
		},
		{
			name: "autorest 404 error",
			err: autorest.DetailedError{
				StatusCode: http.StatusNotFound,
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTooManyRequests(tc.err); got != tc.expected {
				t.Errorf("IsTooManyRequests() = %v, want %v", got, tc.expected)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	futureDate := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	pastDate := time.Now().Add(-30 * time.Second).UTC().Format(http.TimeFormat)

	testCases := []struct {
		name        string
		err         error
		expectOK    bool
		expectExact time.Duration
		expectMin   time.Duration
		expectMax   time.Duration
	}{
		{
			name:     "nil error",
			err:      nil,
			expectOK: false,
		},
		{
			name: "azcore error with integer Retry-After",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"10"}},
				},
			},
			expectOK:    true,
			expectExact: 10 * time.Second,
		},
		{
			name: "azcore error with overflowing integer Retry-After",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"9223372037"}},
				},
			},
			expectOK: false,
		},
		{
			name: "wrapped azcore error with integer Retry-After",
			err: fmt.Errorf("failed to get vm: %w", &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{" 7 "}},
				},
			}),
			expectOK:    true,
			expectExact: 7 * time.Second,
		},
		{
			name: "azcore error with HTTP-date Retry-After",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{futureDate}},
				},
			},
			expectOK:  true,
			expectMin: 20 * time.Second,
			expectMax: 35 * time.Second,
		},
		{
			name: "azcore error with past HTTP-date Retry-After",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{pastDate}},
				},
			},
			expectOK: false,
		},
		{
			name: "azcore error with zero Retry-After",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"0"}},
				},
			},
			expectOK: false,
		},
		{
			name: "azcore error with missing Retry-After header",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{},
				},
			},
			expectOK: false,
		},
		{
			name: "azcore error with nil RawResponse",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
			},
			expectOK: false,
		},
		{
			name: "azcore error with invalid Retry-After value",
			err: &azcore.ResponseError{
				StatusCode: http.StatusTooManyRequests,
				RawResponse: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"not-a-duration"}},
				},
			},
			expectOK: false,
		},
		{
			name: "autorest error with integer Retry-After",
			err: autorest.DetailedError{
				StatusCode: http.StatusTooManyRequests,
				Response: &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"15"}},
				},
			},
			expectOK:    true,
			expectExact: 15 * time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := RetryAfter(tc.err)
			if ok != tc.expectOK {
				t.Fatalf("RetryAfter() ok = %v, want %v (duration=%v)", ok, tc.expectOK, got)
			}
			if !tc.expectOK {
				return
			}
			if tc.expectExact > 0 && got != tc.expectExact {
				t.Errorf("RetryAfter() = %v, want %v", got, tc.expectExact)
			}
			if tc.expectMin > 0 && (got < tc.expectMin || got > tc.expectMax) {
				t.Errorf("RetryAfter() = %v, want between %v and %v", got, tc.expectMin, tc.expectMax)
			}
		})
	}
}
