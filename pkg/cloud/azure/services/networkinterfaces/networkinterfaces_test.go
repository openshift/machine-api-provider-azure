package networkinterfaces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Azure/go-autorest/autorest"
	. "github.com/onsi/gomega"
	configv1 "github.com/openshift/api/config/v1"
	machinev1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure/actuators"
)

// fakeResourceManager answers the Azure Resource Manager requests that are made while a network
// interface is created and records the network interface request bodies.
type fakeResourceManager struct {
	mu                 sync.Mutex
	nicRequests        [][]byte
	unexpectedRequests []string
	// writeErrors records failed response writes, so that the test can report them instead of
	// failing from the handler goroutine.
	writeErrors []error
}

// writeResponse writes body as the response to r and records a failed write. f.mu must be held.
func (f *fakeResourceManager) writeResponse(w http.ResponseWriter, r *http.Request, body string) {
	if _, err := io.WriteString(w, body); err != nil {
		f.writeErrors = append(f.writeErrors, fmt.Errorf("writing response to %s %s: %w", r.Method, r.URL.Path, err))
	}
}

func (f *fakeResourceManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/virtualNetworks/test-vnet/subnets/test-subnet"):
		f.writeResponse(w, r, `{"id":"/subscriptions/test/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet","name":"test-subnet","properties":{"addressPrefix":"10.0.0.0/24"}}`)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/providers/Microsoft.Compute/skus"):
		f.writeResponse(w, r, `{"value":[{"name":"Standard_D4s_v3","resourceType":"virtualMachines","locations":["test-location"]}]}`)
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/networkInterfaces/test-nic"):
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.nicRequests = append(f.nicRequests, body)
		f.writeResponse(w, r, `{"name":"test-nic","properties":{"provisioningState":"Succeeded"}}`)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networkInterfaces/test-nic"):
		// The SDK reads the network interface after the create or update operation completes.
		f.writeResponse(w, r, `{"name":"test-nic","properties":{"provisioningState":"Succeeded"}}`)
	default:
		f.unexpectedRequests = append(f.unexpectedRequests, r.Method+" "+r.URL.Path)
		http.Error(w, "unexpected request", http.StatusNotFound)
	}
}

// testSubscriptionCounter gives every request capture its own subscription, because the resource
// SKU cache is shared per location and subscription.
var testSubscriptionCounter atomic.Int32

// captureNICRequestProperties creates a network interface with the public Azure network interface service
// against a fake Azure Resource Manager and returns the properties of the request that was sent.
func captureNICRequestProperties(g Gomega, ipForwarding bool) map[string]interface{} {
	resourceManager := &fakeResourceManager{}
	server := httptest.NewServer(resourceManager)
	defer server.Close()

	scope := actuators.NewFakeMachineScope(actuators.FakeMachineScopeParams{
		AzureClients: actuators.AzureClients{
			SubscriptionID:          fmt.Sprintf("ip-forwarding-test-%d", testSubscriptionCounter.Add(1)),
			Authorizer:              autorest.NullAuthorizer{},
			ResourceManagerEndpoint: server.URL,
		},
		Context: context.Background(),
		Machine: &machinev1.Machine{},
		MachineConfig: &machinev1.AzureMachineProviderSpec{
			ResourceGroup:        "test-rg",
			NetworkResourceGroup: "test-rg",
			Location:             "test-location",
			VMSize:               "Standard_D4s_v3",
		},
		CloudEnv: string(configv1.AzurePublicCloud),
	})
	svc, ok := NewService(scope).(*Service)
	g.ExpectWithOffset(1, ok).To(BeTrue(), "expected the public Azure network interface service")

	err := svc.CreateOrUpdate(context.Background(), &Spec{
		Name:         "test-nic",
		SubnetName:   "test-subnet",
		VnetName:     "test-vnet",
		IPForwarding: ipForwarding,
	})

	resourceManager.mu.Lock()
	defer resourceManager.mu.Unlock()
	// Check the response writes first, so that a failed write is reported even when it made the
	// client operation fail.
	g.ExpectWithOffset(1, resourceManager.writeErrors).To(BeEmpty(), "expected every fake Azure Resource Manager response to be written")
	g.ExpectWithOffset(1, err).ToNot(HaveOccurred())
	g.ExpectWithOffset(1, resourceManager.unexpectedRequests).To(BeEmpty())
	g.ExpectWithOffset(1, resourceManager.nicRequests).To(HaveLen(1))

	var request map[string]interface{}
	g.ExpectWithOffset(1, json.Unmarshal(resourceManager.nicRequests[0], &request)).To(Succeed())
	properties, ok := request["properties"].(map[string]interface{})
	g.ExpectWithOffset(1, ok).To(BeTrue(), "expected the request to have properties")
	g.ExpectWithOffset(1, properties).To(HaveKey("ipConfigurations"))
	return properties
}

func TestCreateOrUpdateIPForwarding(t *testing.T) {
	t.Run("sends enableIPForwarding true when IP forwarding is requested", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(captureNICRequestProperties(g, true)).To(HaveKeyWithValue("enableIPForwarding", true))
	})

	t.Run("does not send enableIPForwarding when IP forwarding is not requested", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(captureNICRequestProperties(g, false)).ToNot(HaveKey("enableIPForwarding"))
	})

	t.Run("does not change any other network interface property", func(t *testing.T) {
		g := NewWithT(t)

		withIPForwarding := captureNICRequestProperties(g, true)
		withoutIPForwarding := captureNICRequestProperties(g, false)

		delete(withIPForwarding, "enableIPForwarding")
		g.Expect(withIPForwarding).To(Equal(withoutIPForwarding))
	})
}

// errResponseWrite is returned by failingResponseWriter for every body write.
var errResponseWrite = errors.New("response write failed")

// failingResponseWriter is an http.ResponseWriter whose body writes always fail.
type failingResponseWriter struct {
	header http.Header
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errResponseWrite
}

func (w *failingResponseWriter) WriteHeader(int) {}

func TestFakeResourceManagerRecordsResponseWriteErrors(t *testing.T) {
	testCases := []struct {
		name   string
		method string
		path   string
	}{
		{
			name:   "subnet",
			method: http.MethodGet,
			path:   "/subscriptions/test/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/test-subnet",
		},
		{
			name:   "resource SKUs",
			method: http.MethodGet,
			path:   "/subscriptions/test/providers/Microsoft.Compute/skus",
		},
		{
			name:   "network interface create or update",
			method: http.MethodPut,
			path:   "/subscriptions/test/resourceGroups/test-rg/providers/Microsoft.Network/networkInterfaces/test-nic",
		},
		{
			name:   "network interface read",
			method: http.MethodGet,
			path:   "/subscriptions/test/resourceGroups/test-rg/providers/Microsoft.Network/networkInterfaces/test-nic",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			resourceManager := &fakeResourceManager{}
			resourceManager.ServeHTTP(&failingResponseWriter{}, httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}")))

			resourceManager.mu.Lock()
			defer resourceManager.mu.Unlock()
			g.Expect(resourceManager.unexpectedRequests).To(BeEmpty())
			g.Expect(resourceManager.writeErrors).To(HaveLen(1))
			g.Expect(resourceManager.writeErrors[0]).To(MatchError(errResponseWrite))
			g.Expect(resourceManager.writeErrors[0].Error()).To(ContainSubstring(tc.method + " " + tc.path))
		})
	}
}
