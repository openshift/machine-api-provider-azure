/*
Copyright 2019 The Kubernetes Authors.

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
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	azureerrors "github.com/Azure/azure-sdk-for-go-extensions/pkg/errors"
	"github.com/Azure/go-autorest/autorest"
)

// ResourceNotFound parses the error to check if its a resource not found
func ResourceNotFound(err error) bool {
	if derr, ok := err.(autorest.DetailedError); ok && derr.StatusCode == http.StatusNotFound {
		return true
	}
	return azureerrors.IsNotFoundErr(err)
}

// InvalidCredentials parses the error to check if its an invalid credentials error
func InvalidCredentials(err error) bool {
	detailedError := autorest.DetailedError{}
	if errors.As(err, &detailedError) && detailedError.StatusCode == http.StatusUnauthorized {
		return true
	}

	azErr := azureerrors.IsResponseError(err)
	return azErr != nil && azErr.StatusCode == http.StatusUnauthorized
}

// IsTooManyRequests parses the error to check if it is an HTTP 429 throttling error.
func IsTooManyRequests(err error) bool {
	detailedError := autorest.DetailedError{}
	if errors.As(err, &detailedError) && detailedError.StatusCode == http.StatusTooManyRequests {
		return true
	}

	azErr := azureerrors.IsResponseError(err)
	return azErr != nil && azErr.StatusCode == http.StatusTooManyRequests
}

// RetryAfter extracts a positive Retry-After duration from an Azure HTTP response error.
// It supports both integer-seconds and HTTP-date formats per RFC 9110.
func RetryAfter(err error) (time.Duration, bool) {
	detailedError := autorest.DetailedError{}
	if errors.As(err, &detailedError) && detailedError.Response != nil {
		return parseRetryAfter(detailedError.Response.Header.Get("Retry-After"))
	}

	azErr := azureerrors.IsResponseError(err)
	if azErr != nil && azErr.RawResponse != nil {
		return parseRetryAfter(azErr.RawResponse.Header.Get("Retry-After"))
	}

	return 0, false
}

const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

func parseRetryAfter(header string) (time.Duration, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}

	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds > 0 && int64(seconds) <= maxRetryAfterSeconds {
			return time.Duration(seconds) * time.Second, true
		}
		return 0, false
	}

	if retryAt, err := http.ParseTime(header); err == nil {
		if d := time.Until(retryAt); d > 0 {
			return d, true
		}
	}

	return 0, false
}
