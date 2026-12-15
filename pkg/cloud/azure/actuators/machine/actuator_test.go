/*
Copyright 2018 The Kubernetes Authors.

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

package machine

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	"github.com/Azure/azure-sdk-for-go/services/network/mgmt/2021-02-01/network"
	"github.com/Azure/go-autorest/autorest/to"
	"github.com/ghodss/yaml"
	"github.com/golang/mock/gomock"
	configv1 "github.com/openshift/api/config/v1"
	machinev1 "github.com/openshift/api/machine/v1beta1"
	"github.com/openshift/machine-api-operator/pkg/controller/machine"
	machineapierrors "github.com/openshift/machine-api-operator/pkg/controller/machine"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure/actuators"
	mock_azure "github.com/openshift/machine-api-provider-azure/pkg/cloud/azure/mock"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure/services/virtualmachines"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	controllerclient "sigs.k8s.io/controller-runtime/pkg/client"
	controllerfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var (
	_ machine.Actuator = (*Actuator)(nil)
)

const globalInfrastuctureName = "cluster"

func init() {
	if err := machinev1.AddToScheme(scheme.Scheme); err != nil {
		klog.Fatal(err)
	}

	configv1.AddToScheme(scheme.Scheme)
}

func providerSpecFromMachine(in *machinev1.AzureMachineProviderSpec) (*machinev1.ProviderSpec, error) {
	bytes, err := yaml.Marshal(in)
	if err != nil {
		return nil, err
	}
	return &machinev1.ProviderSpec{
		Value: &runtime.RawExtension{Raw: bytes},
	}, nil
}

func newMachine(t *testing.T, machineConfig machinev1.AzureMachineProviderSpec, labels map[string]string) *machinev1.Machine {
	providerSpec, err := providerSpecFromMachine(&machineConfig)
	if err != nil {
		t.Fatalf("error encoding provider config: %v", err)
	}
	return &machinev1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "machine-test",
			Labels: labels,
		},
		Spec: machinev1.MachineSpec{
			ProviderSpec: *providerSpec,
		},
	}
}

func newFakeMachineScope(t *testing.T, label string, cloudEnv string) *actuators.MachineScope {
	labels := make(map[string]string)
	labels[actuators.MachineRoleLabel] = label
	labels[machinev1.MachineClusterIDLabel] = "clusterID"
	machineConfig := machinev1.AzureMachineProviderSpec{}
	m := newMachine(t, machineConfig, labels)
	return actuators.NewFakeMachineScope(actuators.FakeMachineScopeParams{
		Context: context.Background(),
		Machine: m,
		MachineConfig: &machinev1.AzureMachineProviderSpec{
			ResourceGroup:   "dummyResourceGroup",
			Location:        "dummyLocation",
			Subnet:          "dummySubnet",
			Vnet:            "dummyVnet",
			ManagedIdentity: "dummyIdentity",
		},
		MachineStatus: &machinev1.AzureMachineProviderStatus{},
		CloudEnv:      cloudEnv,
	})
}

func newFakeReconciler(t *testing.T) *Reconciler {
	fakeSuccessSvc := &azure.FakeSuccessService{}
	fakeVMSuccessSvc := &FakeVMService{
		Name:              "machine-test",
		ID:                "machine-test-ID",
		ProvisioningState: "Succeeded",
	}
	mockCtrl := gomock.NewController(t)
	availabilityZonesSvc := mock_azure.NewMockService(mockCtrl)
	availabilityZonesSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).AnyTimes()
	availabilitySetsSvc := mock_azure.NewMockService(mockCtrl)
	availabilitySetsSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	networkInterfacesSvc := mock_azure.NewMockService(mockCtrl)
	fakeGetRetVal := struct {
		InterfacePropertiesFormat network.InterfacePropertiesFormat
	}{
		InterfacePropertiesFormat: network.InterfacePropertiesFormat{
			DNSSettings: &network.InterfaceDNSSettings{
				InternalDomainNameSuffix: to.StringPtr("dummy.local"),
			},
			IPConfigurations: &[]network.InterfaceIPConfiguration{},
		},
	}
	networkInterfacesSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(fakeGetRetVal, nil).AnyTimes()
	networkInterfacesSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	networkInterfacesSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	return &Reconciler{
		scope:                     newFakeMachineScope(t, actuators.ControlPlane, string(configv1.AzurePublicCloud)),
		networkInterfacesSvc:      networkInterfacesSvc,
		virtualMachinesSvc:        fakeVMSuccessSvc,
		virtualMachinesExtSvc:     fakeSuccessSvc,
		disksSvc:                  fakeSuccessSvc,
		publicIPSvc:               fakeSuccessSvc,
		availabilityZonesSvc:      availabilityZonesSvc,
		availabilitySetsSvc:       availabilitySetsSvc,
		interfaceLoadBalancersSvc: fakeSuccessSvc,
	}
}

func newFakeReconcilerWithScope(t *testing.T, scope *actuators.MachineScope) *Reconciler {
	fakeSuccessSvc := &azure.FakeSuccessService{}
	fakeVMSuccessSvc := &FakeVMService{
		Name:              "machine-test",
		ID:                "machine-test-ID",
		ProvisioningState: "Succeeded",
	}
	mockCtrl := gomock.NewController(t)
	availabilityZonesSvc := mock_azure.NewMockService(mockCtrl)
	availabilityZonesSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).AnyTimes()
	return &Reconciler{
		scope:                 scope,
		availabilityZonesSvc:  availabilityZonesSvc,
		networkInterfacesSvc:  fakeSuccessSvc,
		virtualMachinesSvc:    fakeVMSuccessSvc,
		virtualMachinesExtSvc: fakeSuccessSvc,
	}
}

// FakeVMService generic vm service
type FakeVMService struct {
	Name                    string
	ID                      string
	ProvisioningState       string
	GetCallCount            int
	CreateOrUpdateCallCount int
	DeleteCallCount         int
}

// Get returns fake success.
func (s *FakeVMService) Get(ctx context.Context, spec azure.Spec) (interface{}, error) {
	s.GetCallCount++
	vm := armcompute.VirtualMachine{
		ID:   to.StringPtr(s.ID),
		Name: to.StringPtr(s.Name),
		Properties: &armcompute.VirtualMachineProperties{
			ProvisioningState: to.StringPtr(s.ProvisioningState),
			NetworkProfile: &armcompute.NetworkProfile{
				NetworkInterfaces: []*armcompute.NetworkInterfaceReference{
					{
						ID:         to.StringPtr("machine-test-nic"),
						Properties: &armcompute.NetworkInterfaceReferenceProperties{},
					},
				},
			},
		},
	}
	return armcompute.VirtualMachinesClientGetResponse{VirtualMachine: vm}, nil
}

// CreateOrUpdate returns fake success.
func (s *FakeVMService) CreateOrUpdate(ctx context.Context, spec azure.Spec) error {
	s.CreateOrUpdateCallCount++
	return nil
}

// Delete returns fake success.
func (s *FakeVMService) Delete(ctx context.Context, spec azure.Spec) error {
	s.DeleteCallCount++
	return nil
}

type FakeBrokenVmService struct {
	FakeVMService
	ErrorToReturn error
}

// Get returns fake error.
func (s *FakeBrokenVmService) Get(ctx context.Context, spec azure.Spec) (interface{}, error) {
	s.GetCallCount++
	return nil, s.ErrorToReturn
}

// FakeVMService generic vm service
type FakeCountService struct {
	GetCallCount            int
	CreateOrUpdateCallCount int
	DeleteCallCount         int
}

// Get returns fake success.
func (s *FakeCountService) Get(ctx context.Context, spec azure.Spec) (interface{}, error) {
	s.GetCallCount++
	return nil, nil
}

// CreateOrUpdate returns fake success.
func (s *FakeCountService) CreateOrUpdate(ctx context.Context, spec azure.Spec) error {
	s.CreateOrUpdateCallCount++
	return nil
}

// Delete returns fake success.
func (s *FakeCountService) Delete(ctx context.Context, spec azure.Spec) error {
	s.DeleteCallCount++
	return nil
}

func TestReconcilerSuccess(t *testing.T) {
	fakeReconciler := newFakeReconciler(t)

	if err := fakeReconciler.Create(context.Background()); err != nil {
		t.Errorf("failed to create machine: %+v", err)
	}

	if err := fakeReconciler.Update(context.Background()); err != nil {
		t.Errorf("failed to update machine: %+v", err)
	}

	if _, err := fakeReconciler.Exists(context.Background()); err != nil {
		t.Errorf("failed to check if machine exists: %+v", err)
	}

	if err := fakeReconciler.Delete(context.Background()); err != nil {
		t.Errorf("failed to delete machine: %+v", err)
	}
}

func TestReconcileFailure(t *testing.T) {
	fakeFailureSvc := &azure.FakeFailureService{}
	fakeReconciler := newFakeReconciler(t)
	fakeReconciler.networkInterfacesSvc = fakeFailureSvc
	fakeReconciler.virtualMachinesSvc = fakeFailureSvc
	fakeReconciler.virtualMachinesExtSvc = fakeFailureSvc

	if err := fakeReconciler.Create(context.Background()); err == nil {
		t.Errorf("expected create to fail")
	}

	if err := fakeReconciler.Update(context.Background()); err == nil {
		t.Errorf("expected update to fail")
	}

	if _, err := fakeReconciler.Exists(context.Background()); err == nil {
		t.Errorf("expected exists to fail")
	}

	if err := fakeReconciler.Delete(context.Background()); err == nil {
		t.Errorf("expected delete to fail")
	}
}

func TestReconcileCreateVMExists(t *testing.T) {
	// This is a legacy test which calls Create() for a VM that has a Failed
	// provisioning state, i.e. a VM that already exists. This will not happen,
	// as the prior successful Exists() call will send us down the Update() path
	// instead. While this would never happen, if it ever did we expect to call
	// CreateOrUpdate, which is idempotent.

	fakeReconciler := newFakeReconciler(t)
	fakeVMService := &FakeVMService{
		Name:              "machine-test",
		ID:                "machine-test-ID",
		ProvisioningState: "Failed",
	}
	fakeReconciler.virtualMachinesSvc = fakeVMService
	fakeDiskService := &FakeCountService{}
	fakeReconciler.disksSvc = fakeDiskService
	fakeNicService := &FakeCountService{}
	fakeReconciler.networkInterfacesSvc = fakeNicService

	if err := fakeReconciler.Create(t.Context()); err != nil {
		t.Errorf("expected create not to fail")
	}

	if fakeVMService.GetCallCount != 1 {
		t.Errorf("expected get to be called just once")
	}

	if fakeVMService.CreateOrUpdateCallCount != 1 {
		t.Errorf("expected createorupdate to be called")
	}
}

// FakeVMCheckZonesService generic fake vm zone service
type FakeVMCheckZonesService struct {
	checkZones []string
	created    bool
}

// Get returns fake success.
func (s *FakeVMCheckZonesService) Get(ctx context.Context, spec azure.Spec) (interface{}, error) {
	if !s.created {
		return nil, errors.New("vm not found")
	}

	vm := armcompute.VirtualMachine{
		Properties: &armcompute.VirtualMachineProperties{},
	}
	return armcompute.VirtualMachinesClientGetResponse{VirtualMachine: vm}, nil
}

// CreateOrUpdate returns fake success.
func (s *FakeVMCheckZonesService) CreateOrUpdate(ctx context.Context, spec azure.Spec) error {
	vmSpec, ok := spec.(*virtualmachines.Spec)
	if !ok {
		return errors.New("invalid vm specification")
	}

	if len(s.checkZones) <= 0 {
		s.created = true
		return nil
	}
	for _, zone := range s.checkZones {
		if strings.EqualFold(zone, vmSpec.Zone) {
			s.created = true
			return nil
		}
	}

	return errors.New("invalid input zone")
}

// Delete returns fake success.
func (s *FakeVMCheckZonesService) Delete(ctx context.Context, spec azure.Spec) error {
	return nil
}

// FakeAvailabilityZonesService generic fake availability zones
type FakeAvailabilityZonesService struct {
	zonesResponse []string
}

// Get returns fake success.
func (s *FakeAvailabilityZonesService) Get(ctx context.Context, spec azure.Spec) (interface{}, error) {
	return s.zonesResponse, nil
}

// CreateOrUpdate returns fake success.
func (s *FakeAvailabilityZonesService) CreateOrUpdate(ctx context.Context, spec azure.Spec) error {
	return nil
}

// Delete returns fake success.
func (s *FakeAvailabilityZonesService) Delete(ctx context.Context, spec azure.Spec) error {
	return nil
}

func TestAvailabilityZones(t *testing.T) {
	fakeScope := newFakeMachineScope(t, actuators.ControlPlane, string(configv1.AzurePublicCloud))
	fakeReconciler := newFakeReconcilerWithScope(t, fakeScope)

	fakeReconciler.scope.MachineConfig.Zone = "2"
	fakeReconciler.virtualMachinesSvc = &FakeVMCheckZonesService{
		checkZones: []string{"2"},
	}
	if err := fakeReconciler.Create(context.Background()); err != nil {
		t.Errorf("failed to create machine: %+v", err)
	}

	fakeReconciler.scope.MachineConfig.Zone = ""
	fakeReconciler.virtualMachinesSvc = &FakeVMCheckZonesService{
		checkZones: []string{""},
	}
	if err := fakeReconciler.Create(context.Background()); err != nil {
		t.Errorf("failed to create machine: %+v", err)
	}

	fakeReconciler.scope.MachineConfig.Zone = "1"
	fakeReconciler.virtualMachinesSvc = &FakeVMCheckZonesService{
		checkZones: []string{"3"},
	}
	if err := fakeReconciler.Create(context.Background()); err == nil {
		t.Errorf("expected create to fail due to zone mismatch")
	}
}

func TestGetZone(t *testing.T) {
	testCases := []struct {
		inputZone string
		expected  string
	}{
		{
			inputZone: "",
			expected:  "",
		},
		{
			inputZone: "3",
			expected:  "3",
		},
	}

	for _, tc := range testCases {
		fakeScope := newFakeMachineScope(t, actuators.ControlPlane, string(configv1.AzurePublicCloud))
		fakeReconciler := newFakeReconcilerWithScope(t, fakeScope)
		fakeReconciler.scope.MachineConfig.Zone = tc.inputZone

		zones := []string{"1", "2", "3"}
		fakeReconciler.availabilityZonesSvc = &FakeAvailabilityZonesService{
			zonesResponse: zones,
		}

		got, err := fakeReconciler.getZone(context.Background())
		if err != nil {
			t.Fatalf("unexpected error getting zone")
		}

		if !strings.EqualFold(tc.expected, got) {
			t.Errorf("expected: %v, got: %v", tc.expected, got)
		}
	}
}

func TestCustomUserData(t *testing.T) {
	fakeScope := newFakeMachineScope(t, actuators.Node, string(configv1.AzurePublicCloud))
	userDataSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testCustomUserData",
			Namespace: fakeScope.Namespace(),
		},
		Data: map[string][]byte{
			"userData": []byte("test-userdata"),
		},
	}
	fakeScope.CoreClient = controllerfake.NewClientBuilder().WithObjects(userDataSecret).Build()
	fakeScope.MachineConfig.UserDataSecret = &corev1.SecretReference{Name: userDataSecret.Name, Namespace: fakeScope.Namespace()}
	fakeReconciler := newFakeReconcilerWithScope(t, fakeScope)
	fakeReconciler.virtualMachinesSvc = &FakeVMCheckZonesService{}
	if err := fakeReconciler.Create(context.Background()); err != nil {
		t.Errorf("expected create to succeed %v", err)
	}

	userData, err := fakeReconciler.getCustomUserData()
	if err != nil {
		t.Errorf("expected get custom data to succeed %v", err)
	}

	if userData != base64.StdEncoding.EncodeToString([]byte("test-userdata")) {
		t.Errorf("expected userdata to be test-userdata, but found %s", userData)
	}
}

func TestCustomDataFailures(t *testing.T) {
	fakeScope := newFakeMachineScope(t, actuators.Node, string(configv1.AzurePublicCloud))
	userDataSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testCustomUserData",
			Namespace: "dummyNamespace",
		},
		Data: map[string][]byte{
			"userData": []byte("test-userdata"),
		},
	}
	fakeScope.CoreClient = controllerfake.NewClientBuilder().WithObjects(userDataSecret).Build()
	fakeScope.MachineConfig.UserDataSecret = &corev1.SecretReference{Name: "testCustomUserData"}
	fakeReconciler := newFakeReconcilerWithScope(t, fakeScope)
	fakeReconciler.virtualMachinesSvc = &FakeVMCheckZonesService{}

	fakeScope.MachineConfig.UserDataSecret = &corev1.SecretReference{Name: "testFailure"}
	if err := fakeReconciler.Create(context.Background()); err == nil {
		t.Errorf("expected create to fail")
	}

	if _, err := fakeReconciler.getCustomUserData(); err == nil {
		t.Errorf("expected get custom data to fail")
	}

	userDataSecret.Data = map[string][]byte{
		"notUserData": []byte("test-notuserdata"),
	}
	fakeScope.CoreClient = controllerfake.NewClientBuilder().WithObjects(userDataSecret).Build()
	if _, err := fakeReconciler.getCustomUserData(); err == nil {
		t.Errorf("expected get custom data to fail, due to missing userdata")
	}
}

func TestMachineEvents(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-ghfd",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	machine, err := stubMachine()
	if err != nil {
		t.Fatal(err)
	}

	machinePc := stubProviderConfig()
	machinePc.Subnet = ""
	machinePc.Vnet = ""
	machinePc.VMSize = ""
	providerSpec, err := actuators.RawExtensionFromProviderSpec(machinePc)
	if err != nil {
		t.Fatalf("EncodeMachineSpec failed: %v", err)
	}

	invalidMachine := machine.DeepCopy()
	invalidMachine.Spec.ProviderSpec = machinev1.ProviderSpec{Value: providerSpec}

	azureCredentialsSecret := StubAzureCredentialsSecret()
	invalidAzureCredentialsSecret := StubAzureCredentialsSecret()
	delete(invalidAzureCredentialsSecret.Data, "azure_client_id")

	cases := []struct {
		name       string
		machine    *machinev1.Machine
		credSecret *corev1.Secret
		error      string
		operation  func(actuator *Actuator, machine *machinev1.Machine)
		event      string
	}{
		{
			name:       "Create machine event failed (scope)",
			machine:    machine,
			credSecret: invalidAzureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Create(context.TODO(), machine)
			},
			event: "Warning FailedCreate InvalidConfiguration: failed to create machine \"azure-actuator-testing-machine\" scope: failed to update cluster: azure client id not found in secret default/azure-credentials-secret (azure_client_id) or environment variable AZURE_CLIENT_ID",
		},
		{
			name:       "Create machine event failed (reconciler)",
			machine:    invalidMachine,
			credSecret: azureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Create(context.TODO(), machine)
			},
			event: "Warning FailedCreate InvalidConfiguration: failed to reconcile machine \"azure-actuator-testing-machine\": failed to create nic azure-actuator-testing-machine-nic for machine azure-actuator-testing-machine: MachineConfig vnet is missing on machine azure-actuator-testing-machine",
		},
		{
			name:       "Create machine event succeed",
			machine:    machine,
			credSecret: azureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Create(context.TODO(), machine)
			},
			event: fmt.Sprintf("Normal Created Created machine %q", machine.Name),
		},
		{
			name:       "Update machine event failed (scope)",
			machine:    machine,
			credSecret: invalidAzureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Update(context.TODO(), machine)
			},
			event: "Warning FailedUpdate UpdateError: failed to create machine \"azure-actuator-testing-machine\" scope: failed to update cluster: azure client id not found in secret default/azure-credentials-secret (azure_client_id) or environment variable AZURE_CLIENT_ID",
		},
		{
			name:       "Update machine event succeed",
			machine:    machine,
			credSecret: azureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Update(context.TODO(), machine)
			},
			event: fmt.Sprintf("Normal Updated Updated machine %q. State: %s", machine.Name, machinev1.VMStateRunning),
		},
		{
			name:       "Delete machine event failed (scope)",
			machine:    machine,
			credSecret: invalidAzureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Delete(context.TODO(), machine)
			},
			event: "Warning FailedDelete DeleteError: failed to create machine \"azure-actuator-testing-machine\" scope: failed to update cluster: azure client id not found in secret default/azure-credentials-secret (azure_client_id) or environment variable AZURE_CLIENT_ID",
		},
		{
			name:       "Delete machine event failed (reconciler)",
			machine:    invalidMachine,
			credSecret: azureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Delete(context.TODO(), machine)
			},
			event: "Warning FailedDelete DeleteError: failed to delete machine \"azure-actuator-testing-machine\": MachineConfig vnet is missing on machine azure-actuator-testing-machine",
		},
		{
			name:       "Delete machine event succeed",
			machine:    machine,
			credSecret: azureCredentialsSecret,
			operation: func(actuator *Actuator, machine *machinev1.Machine) {
				actuator.Delete(context.TODO(), machine)
			},
			event: fmt.Sprintf("Normal Deleted Deleted machine %q", machine.Name),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := controllerfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(tc.credSecret, StubAzureUserDataSecret(), infra).WithStatusSubresource(&machinev1.Machine{}).Build()

			m := tc.machine.DeepCopy()
			if err := cs.Create(context.TODO(), m); err != nil {
				t.Fatal(err)
			}

			mockCtrl := gomock.NewController(t)
			networkSvc := mock_azure.NewMockService(mockCtrl)
			vmSvc := mock_azure.NewMockService(mockCtrl)
			vmExtSvc := mock_azure.NewMockService(mockCtrl)
			pipSvc := mock_azure.NewMockService(mockCtrl)
			disksSvc := mock_azure.NewMockService(mockCtrl)
			availabilityZonesSvc := mock_azure.NewMockService(mockCtrl)
			availabilitySetsSvc := mock_azure.NewMockService(mockCtrl)

			eventsChannel := make(chan string, 1)

			machineActuator := NewActuator(ActuatorParams{
				CoreClient: cs,
				ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
					return &Reconciler{
						scope:                 scope,
						availabilityZonesSvc:  availabilityZonesSvc,
						availabilitySetsSvc:   availabilitySetsSvc,
						networkInterfacesSvc:  networkSvc,
						virtualMachinesSvc:    vmSvc,
						virtualMachinesExtSvc: vmExtSvc,
						publicIPSvc:           pipSvc,
						disksSvc:              disksSvc,
					}
				},
				// use fake recorder and store an event into one item long buffer for subsequent check
				EventRecorder: &record.FakeRecorder{
					Events: eventsChannel,
				},
			})

			networkSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			vm := armcompute.VirtualMachine{
				ID:   ptr.To[string]("vm-id"),
				Name: ptr.To[string]("vm-name"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To[string]("Succeeded"),
					InstanceView: &armcompute.VirtualMachineInstanceView{
						Statuses: []*armcompute.InstanceViewStatus{
							{Code: ptr.To("ProvisioningState/succeeded")},
							{Code: ptr.To("PowerState/running")},
						},
					},
					HardwareProfile: &armcompute.HardwareProfile{
						VMSize: ptr.To(armcompute.VirtualMachineSizeTypesStandardB2Ms),
					},
					OSProfile: &armcompute.OSProfile{
						ComputerName: ptr.To[string]("vm-name"),
					},
				},
			}
			vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(armcompute.VirtualMachinesClientGetResponse{VirtualMachine: vm}, nil).AnyTimes()
			vmSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			vmSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			disksSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			networkSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			pipSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			availabilityZonesSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).AnyTimes()
			availabilitySetsSvc.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

			tc.operation(machineActuator, m)

			select {
			case event := <-eventsChannel:
				if event != tc.event {
					t.Errorf("Expected %q event, got %q", tc.event, event)
				}
			default:
				t.Errorf("Expected %q event, got none", tc.event)
			}
		})
	}
}

func TestStatusCodeBasedCreationErrors(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-yuhg",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	machine, err := stubMachine()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		operation  func(actuator *Actuator, machine *machinev1.Machine)
		statusCode int
		requeable  bool
	}{
		{
			name:       "InvalidConfig",
			statusCode: 400,
			requeable:  false,
		},
		{
			name:       "CreateMachine",
			statusCode: 300,
			requeable:  true,
		},
		{
			name:       "CreateMachine",
			statusCode: 401,
			requeable:  true,
		},

		{
			name:       "TooManyRequests",
			statusCode: 429,
			requeable:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := controllerfake.NewClientBuilder().WithObjects(
				StubAzureCredentialsSecret(), StubAzureUserDataSecret(), infra).Build()

			mockCtrl := gomock.NewController(t)
			networkSvc := mock_azure.NewMockService(mockCtrl)
			vmSvc := mock_azure.NewMockService(mockCtrl)
			availabilityZonesSvc := mock_azure.NewMockService(mockCtrl)

			eventsChannel := make(chan string, 1)

			machineActuator := NewActuator(ActuatorParams{
				CoreClient: cs,
				ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
					return &Reconciler{
						scope:                scope,
						networkInterfacesSvc: networkSvc,
						virtualMachinesSvc:   vmSvc,
						availabilityZonesSvc: availabilityZonesSvc,
					}
				},
				// use fake recorder and store an event into one item long buffer for subsequent check
				EventRecorder: &record.FakeRecorder{
					Events: eventsChannel,
				},
			})

			networkSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			var azureErr error = &azcore.ResponseError{
				ErrorCode:  fmt.Sprintf("StatusCode=%d", tc.statusCode),
				StatusCode: tc.statusCode,
			}
			wrapErr := fmt.Errorf("failed to create or get machine: %w", azureErr)
			vmSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(wrapErr).Times(1)
			availabilityZonesSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).Times(1)

			_, ok := machineActuator.Create(context.TODO(), machine).(*machineapierrors.RequeueAfterError)
			if ok && !tc.requeable {
				t.Error("Error is not requeable but was requeued")
			}
			if !ok && tc.requeable {
				t.Error("Error is requeable but was not requeued")
			}

			select {
			case event := <-eventsChannel:
				if !strings.Contains(event, azureErr.Error()) {
					t.Errorf("Expected event to contain error %q, got %q", azureErr.Error(), event)
				}
			default:
				t.Errorf("Expected an event containing error %q, got none", azureErr.Error())
			}
		})
	}
}

func TestActuatorUpdateFailedVM(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-failed-vm",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	cases := []struct {
		name          string
		initialPhase  *string
		expectError   bool
		expectedPhase *string
	}{
		{
			name:          "VM Failed while phase is nil (treated as Provisioning) should be terminal",
			initialPhase:  nil,
			expectError:   true,
			expectedPhase: ptr.To(machinev1.PhaseFailed),
		},
		{
			name:          "VM Failed while phase is Provisioning should be terminal",
			initialPhase:  ptr.To(machinev1.PhaseProvisioning),
			expectError:   true,
			expectedPhase: ptr.To(machinev1.PhaseFailed),
		},
		{
			name:          "VM Failed while phase is Provisioned should be terminal",
			initialPhase:  ptr.To(machinev1.PhaseProvisioned),
			expectError:   true,
			expectedPhase: ptr.To(machinev1.PhaseFailed),
		},
		{
			name:          "VM Failed while phase is Running should continue reconciling",
			initialPhase:  ptr.To(machinev1.PhaseRunning),
			expectError:   false,
			expectedPhase: ptr.To(machinev1.PhaseRunning),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			machine, err := stubMachine()
			if err != nil {
				t.Fatal(err)
			}
			machine.Status.Phase = tc.initialPhase

			cs := controllerfake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(StubAzureCredentialsSecret(), infra).
				WithStatusSubresource(&machinev1.Machine{}).
				Build()

			m := machine.DeepCopy()
			if err := cs.Create(t.Context(), m); err != nil {
				t.Fatal(err)
			}

			mockCtrl := gomock.NewController(t)
			vmSvc := mock_azure.NewMockService(mockCtrl)

			// Return a VM with Failed provisioning state and no
			// NetworkProfile so that the NIC/LB code paths are skipped.
			vm := armcompute.VirtualMachine{
				ID:   ptr.To("vm-id"),
				Name: ptr.To("vm-name"),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Failed"),
					HardwareProfile: &armcompute.HardwareProfile{
						VMSize: ptr.To(armcompute.VirtualMachineSizeTypesStandardB2Ms),
					},
					OSProfile: &armcompute.OSProfile{
						ComputerName: ptr.To("vm-name"),
					},
				},
			}
			vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(
				armcompute.VirtualMachinesClientGetResponse{VirtualMachine: vm}, nil,
			).AnyTimes()

			eventsChannel := make(chan string, 1)

			machineActuator := NewActuator(ActuatorParams{
				CoreClient: cs,
				ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
					return &Reconciler{
						scope:              scope,
						virtualMachinesSvc: vmSvc,
					}
				},
				EventRecorder: &record.FakeRecorder{
					Events: eventsChannel,
				},
			})

			updateErr := machineActuator.Update(t.Context(), m)

			// Verify error expectation.
			if tc.expectError && updateErr == nil {
				t.Fatalf("expected Update to return an error, got nil")
			}
			if !tc.expectError && updateErr != nil {
				t.Fatalf("expected Update to succeed, got: %v", updateErr)
			}

			// When an error is expected, verify it is a CreateMachine
			// MachineError (terminal failure).
			if tc.expectError {
				var machineErr *machineapierrors.MachineError
				if !errors.As(updateErr, &machineErr) {
					t.Fatalf("expected a *MachineError, got %T: %v", updateErr, updateErr)
				}
				if machineErr.Reason != machinev1.CreateMachineError {
					t.Errorf("expected error reason %v, got %v", machinev1.CreateMachineError, machineErr.Reason)
				}
			}

			// Verify in-memory Phase on the machine object.
			if !reflect.DeepEqual(m.Status.Phase, tc.expectedPhase) {
				t.Errorf("expected in-memory Phase %v, got %v",
					ptr.Deref(tc.expectedPhase, "<nil>"),
					ptr.Deref(m.Status.Phase, "<nil>"))
			}

			// Verify the Phase has NOT been persisted to the API
			// server. The actuator sets it in-memory for the MAO
			// harness to persist via updateStatus.
			persisted := &machinev1.Machine{}
			if err := cs.Get(context.TODO(), controllerclient.ObjectKeyFromObject(m), persisted); err != nil {
				t.Fatalf("failed to get machine from fake client: %v", err)
			}
			if !reflect.DeepEqual(persisted.Status.Phase, tc.initialPhase) {
				t.Errorf("expected persisted Phase %v (unchanged), got %v",
					ptr.Deref(tc.initialPhase, "<nil>"),
					ptr.Deref(persisted.Status.Phase, "<nil>"))
			}
		})
	}
}

func TestInvalidConfigurationCreationErrors(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-tgfj",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	cases := []struct {
		name          string
		mutateMachine func(*machinev1.Machine)
		mutatePC      func(*machinev1.AzureMachineProviderSpec)
		expectedErr   error
	}{
		{
			name: "Machine Name too long with PublicIP",
			mutateMachine: func(m *machinev1.Machine) {
				m.Name = "MachineNameOverSixtyChars" + "abcdefghijklmnopqrstuvwxyz" + "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
			},
			mutatePC: func(s *machinev1.AzureMachineProviderSpec) {
				s.PublicIP = true
			},
			expectedErr: machineapierrors.InvalidMachineConfiguration("failed to reconcile machine \"MachineNameOverSixtyCharsabcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ\": failed to create nic MachineNameOverSixtyCharsabcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-nic for machine MachineNameOverSixtyCharsabcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ: unable to create Public IP: machine public IP name is longer than 63 characters"),
		},
		{
			name: "Machine Config missing vnet",
			mutatePC: func(s *machinev1.AzureMachineProviderSpec) {
				s.Vnet = ""
			},
			expectedErr: machineapierrors.InvalidMachineConfiguration("failed to reconcile machine \"azure-actuator-testing-machine\": failed to create nic azure-actuator-testing-machine-nic for machine azure-actuator-testing-machine: MachineConfig vnet is missing on machine azure-actuator-testing-machine"),
		},
		{
			name: "Machine Config missing subnet",
			mutatePC: func(s *machinev1.AzureMachineProviderSpec) {
				s.Subnet = ""
			},
			expectedErr: machineapierrors.InvalidMachineConfiguration("failed to reconcile machine \"azure-actuator-testing-machine\": failed to create nic azure-actuator-testing-machine-nic for machine azure-actuator-testing-machine: MachineConfig subnet is missing on machine azure-actuator-testing-machine, skipping machine creation"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := controllerfake.NewClientBuilder().WithObjects(
				StubAzureCredentialsSecret(), StubAzureUserDataSecret(), infra).Build()

			mockCtrl := gomock.NewController(t)
			networkSvc := mock_azure.NewMockService(mockCtrl)
			vmSvc := mock_azure.NewMockService(mockCtrl)

			eventsChannel := make(chan string, 1)

			machineActuator := NewActuator(ActuatorParams{
				CoreClient: cs,
				ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
					return &Reconciler{
						scope:                scope,
						networkInterfacesSvc: networkSvc,
						virtualMachinesSvc:   vmSvc,
					}
				},
				// use fake recorder and store an event into one item long buffer for subsequent check
				EventRecorder: &record.FakeRecorder{
					Events: eventsChannel,
				},
			})

			machine, err := stubMachine()
			if err != nil {
				t.Fatal(err)
			}

			if tc.mutateMachine != nil {
				tc.mutateMachine(machine)
			}

			if tc.mutatePC != nil {
				machinePC := stubProviderConfig()
				tc.mutatePC(machinePC)

				providerSpec, err := actuators.RawExtensionFromProviderSpec(machinePC)
				if err != nil {
					t.Fatalf("unexpected error encoding providerspec: %v", err)
				}
				machine.Spec.ProviderSpec.Value = providerSpec
			}

			err = machineActuator.Create(context.TODO(), machine)
			if !reflect.DeepEqual(err, tc.expectedErr) {
				t.Errorf("Expected: %#v, Got: %#v", tc.expectedErr, err)
			}
		})
	}
}
func TestActuatorThrottling(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-throttling",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	makeResponseErr := func(statusCode int, retryAfter string) error {
		header := http.Header{}
		if retryAfter != "" {
			header.Set("Retry-After", retryAfter)
		}
		return &azcore.ResponseError{
			ErrorCode:  fmt.Sprintf("StatusCode=%d", statusCode),
			StatusCode: statusCode,
			RawResponse: &http.Response{
				StatusCode: statusCode,
				Header:     header,
			},
		}
	}

	testCases := []struct {
		name                string
		azureErr            error
		operation           func(a *Actuator, m *machinev1.Machine, vmSvc, networkSvc, azSvc *mock_azure.MockService, azureErr error) error
		expectRequeue       bool
		expectRequeueIn     time.Duration
		expectStatusWritten *bool
	}{
		{
			name:     "Exists 429 with Retry-After honors header duration",
			azureErr: makeResponseErr(http.StatusTooManyRequests, "10"),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, _, _ *mock_azure.MockService, azureErr error) error {
				vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, azureErr).Times(1)
				_, err := a.Exists(context.TODO(), m)
				return err
			},
			expectRequeue:   true,
			expectRequeueIn: 10 * time.Second,
		},
		{
			name:     "Exists 429 without Retry-After falls back to default requeue",
			azureErr: makeResponseErr(http.StatusTooManyRequests, ""),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, _, _ *mock_azure.MockService, azureErr error) error {
				vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, azureErr).Times(1)
				_, err := a.Exists(context.TODO(), m)
				return err
			},
			expectRequeue:   true,
			expectRequeueIn: defaultRequeueAfter,
		},
		{
			name:     "Exists 500 returns raw error instead of RequeueAfterError",
			azureErr: makeResponseErr(http.StatusInternalServerError, ""),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, _, _ *mock_azure.MockService, azureErr error) error {
				vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, azureErr).Times(1)
				_, err := a.Exists(context.TODO(), m)
				return err
			},
			expectRequeue: false,
		},
		{
			name:     "Update 429 with Retry-After honors header duration",
			azureErr: makeResponseErr(http.StatusTooManyRequests, "7"),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, _, _ *mock_azure.MockService, azureErr error) error {
				vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, azureErr).Times(1)
				return a.Update(context.TODO(), m)
			},
			expectRequeue:   true,
			expectRequeueIn: 7 * time.Second,
		},
		{
			name:     "Create 429 with Retry-After requeues instead of terminal failure",
			azureErr: makeResponseErr(http.StatusTooManyRequests, "15"),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, networkSvc, azSvc *mock_azure.MockService, azureErr error) error {
				networkSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				azSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).Times(1)
				vmSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(azureErr).Times(1)
				return a.Create(context.TODO(), m)
			},
			expectRequeue:       true,
			expectRequeueIn:     15 * time.Second,
			expectStatusWritten: ptr.To(false),
		},
		{
			name:     "Create post-create Update 404 requeues instead of terminal failure",
			azureErr: makeResponseErr(http.StatusNotFound, ""),
			operation: func(a *Actuator, m *machinev1.Machine, vmSvc, networkSvc, azSvc *mock_azure.MockService, azureErr error) error {
				networkSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				azSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return([]string{"testzone"}, nil).Times(1)
				vmSvc.EXPECT().CreateOrUpdate(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, azureErr).Times(1)
				return a.Create(context.TODO(), m)
			},
			expectRequeue:       true,
			expectRequeueIn:     defaultRequeueAfter,
			expectStatusWritten: ptr.To(true),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			machine, err := stubMachine()
			if err != nil {
				t.Fatal(err)
			}

			cs := controllerfake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithObjects(StubAzureCredentialsSecret(), StubAzureUserDataSecret(), infra, machine).
				WithStatusSubresource(&machinev1.Machine{}).
				Build()

			mockCtrl := gomock.NewController(t)
			networkSvc := mock_azure.NewMockService(mockCtrl)
			vmSvc := mock_azure.NewMockService(mockCtrl)
			availabilityZonesSvc := mock_azure.NewMockService(mockCtrl)

			machineActuator := NewActuator(ActuatorParams{
				CoreClient: cs,
				ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
					return &Reconciler{
						scope:                scope,
						networkInterfacesSvc: networkSvc,
						virtualMachinesSvc:   vmSvc,
						availabilityZonesSvc: availabilityZonesSvc,
					}
				},
				EventRecorder: &record.FakeRecorder{
					Events: make(chan string, 1),
				},
			})

			err = tc.operation(machineActuator, machine, vmSvc, networkSvc, availabilityZonesSvc, tc.azureErr)
			if err == nil {
				t.Fatal("expected error, got nil")
			}

			requeueErr, ok := err.(*machineapierrors.RequeueAfterError)
			if ok != tc.expectRequeue {
				t.Fatalf("RequeueAfterError = %v (err=%v), want %v", ok, err, tc.expectRequeue)
			}
			if tc.expectRequeue && requeueErr.RequeueAfter != tc.expectRequeueIn {
				t.Errorf("RequeueAfter = %v, want %v", requeueErr.RequeueAfter, tc.expectRequeueIn)
			}
			if tc.expectStatusWritten != nil {
				updated := &machinev1.Machine{}
				if err := cs.Get(t.Context(), controllerclient.ObjectKeyFromObject(machine), updated); err != nil {
					t.Fatalf("failed to get updated machine: %v", err)
				}
				statusWritten := updated.Status.ProviderStatus != nil
				if statusWritten != *tc.expectStatusWritten {
					t.Errorf("ProviderStatus written = %v, want %v", statusWritten, *tc.expectStatusWritten)
				}
			}
		})
	}
}

func TestActuatorVMCache(t *testing.T) {
	infra := &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: globalInfrastuctureName,
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: "test-vm-cache",
			PlatformStatus: &configv1.PlatformStatus{
				Azure: &configv1.AzurePlatformStatus{
					CloudName: configv1.AzurePublicCloud,
				},
			},
		},
	}

	stubVMResponse := func(name string) armcompute.VirtualMachinesClientGetResponse {
		return armcompute.VirtualMachinesClientGetResponse{
			VirtualMachine: armcompute.VirtualMachine{
				ID:   ptr.To("vm-id-" + name),
				Name: ptr.To(name),
				Properties: &armcompute.VirtualMachineProperties{
					ProvisioningState: ptr.To("Succeeded"),
					HardwareProfile: &armcompute.HardwareProfile{
						VMSize: ptr.To(armcompute.VirtualMachineSizeTypesStandardB2Ms),
					},
					OSProfile: &armcompute.OSProfile{
						ComputerName: ptr.To(name),
					},
				},
			},
		}
	}

	t.Run("Exists caches VM for immediate Update and clears after single use", func(t *testing.T) {
		machine, err := stubMachine()
		if err != nil {
			t.Fatal(err)
		}

		cs := controllerfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(StubAzureCredentialsSecret(), infra).
			WithStatusSubresource(&machinev1.Machine{}).
			Build()

		m := machine.DeepCopy()
		if err := cs.Create(t.Context(), m); err != nil {
			t.Fatal(err)
		}

		mockCtrl := gomock.NewController(t)
		vmSvc := mock_azure.NewMockService(mockCtrl)

		getCalls := 0
		vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ azure.Spec) (interface{}, error) {
				getCalls++
				return stubVMResponse(m.Name), nil
			},
		).Times(2)

		machineActuator := NewActuator(ActuatorParams{
			CoreClient: cs,
			ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
				return &Reconciler{
					scope:              scope,
					virtualMachinesSvc: vmSvc,
				}
			},
			EventRecorder: &record.FakeRecorder{
				Events: make(chan string, 10),
			},
		})

		exists, err := machineActuator.Exists(t.Context(), m)
		if err != nil {
			t.Fatalf("Exists() returned unexpected error: %v", err)
		}
		if !exists {
			t.Fatal("Exists() = false, want true")
		}
		if getCalls != 1 {
			t.Fatalf("after Exists(), vmSvc.Get calls = %d, want 1", getCalls)
		}

		// First Update should reuse the VM cached by Exists (no second Get).
		if err := machineActuator.Update(t.Context(), m); err != nil {
			t.Fatalf("first Update() returned unexpected error: %v", err)
		}
		if getCalls != 1 {
			t.Fatalf("after first Update(), vmSvc.Get calls = %d, want 1", getCalls)
		}

		// Second Update without a preceding Exists should fetch fresh from Azure.
		if err := machineActuator.Update(t.Context(), m); err != nil {
			t.Fatalf("second Update() returned unexpected error: %v", err)
		}
		if getCalls != 2 {
			t.Fatalf("after second Update(), vmSvc.Get calls = %d, want 2", getCalls)
		}
	})

	t.Run("Exists does not cache VM when machine is deleting", func(t *testing.T) {
		machine, err := stubMachine()
		if err != nil {
			t.Fatal(err)
		}
		now := metav1.Now()
		machine.DeletionTimestamp = &now

		cs := controllerfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(StubAzureCredentialsSecret(), infra).
			Build()

		mockCtrl := gomock.NewController(t)
		vmSvc := mock_azure.NewMockService(mockCtrl)
		vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).Return(stubVMResponse(machine.Name), nil).Times(1)

		machineActuator := NewActuator(ActuatorParams{
			CoreClient: cs,
			ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
				return &Reconciler{
					scope:              scope,
					virtualMachinesSvc: vmSvc,
				}
			},
			EventRecorder: &record.FakeRecorder{
				Events: make(chan string, 10),
			},
		})

		exists, err := machineActuator.Exists(t.Context(), machine)
		if err != nil {
			t.Fatalf("Exists() returned unexpected error: %v", err)
		}
		if !exists {
			t.Fatal("Exists() = false, want true")
		}
		if cached := machineActuator.popCachedVM(machine); cached != nil {
			t.Errorf("expected no cached VM for deleting machine, got %+v", cached)
		}
	})

	t.Run("Concurrent Exists and Update across machines are race-free", func(t *testing.T) {
		const numMachines = 10

		cs := controllerfake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(StubAzureCredentialsSecret(), infra).
			WithStatusSubresource(&machinev1.Machine{}).
			Build()

		machines := make([]*machinev1.Machine, numMachines)
		for i := range numMachines {
			m, err := stubMachine()
			if err != nil {
				t.Fatal(err)
			}
			m.Name = fmt.Sprintf("azure-cache-machine-%d", i)
			if err := cs.Create(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			machines[i] = m
		}

		mockCtrl := gomock.NewController(t)
		vmSvc := mock_azure.NewMockService(mockCtrl)
		vmSvc.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _ azure.Spec) (interface{}, error) {
				return stubVMResponse("azure-cache-machine"), nil
			},
		).Times(numMachines)

		machineActuator := NewActuator(ActuatorParams{
			CoreClient: cs,
			ReconcilerBuilder: func(scope *actuators.MachineScope) *Reconciler {
				return &Reconciler{
					scope:              scope,
					virtualMachinesSvc: vmSvc,
				}
			},
			EventRecorder: &record.FakeRecorder{
				Events: make(chan string, 100),
			},
		})

		var wg sync.WaitGroup
		for _, m := range machines {
			wg.Add(1)
			go func(machine *machinev1.Machine) {
				defer wg.Done()
				exists, err := machineActuator.Exists(t.Context(), machine)
				if err != nil {
					t.Errorf("%s: Exists() failed: %v", machine.Name, err)
					return
				}
				if !exists {
					t.Errorf("%s: Exists() = false, want true", machine.Name)
					return
				}
				if err := machineActuator.Update(t.Context(), machine); err != nil {
					t.Errorf("%s: Update() failed: %v", machine.Name, err)
				}
			}(m)
		}
		wg.Wait()
	})
}
