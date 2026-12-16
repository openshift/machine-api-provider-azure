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
	"errors"
	"fmt"
	"sync"
	"time"

	azureerrors "github.com/Azure/azure-sdk-for-go-extensions/pkg/errors"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	machinev1 "github.com/openshift/api/machine/v1beta1"
	machineapierrors "github.com/openshift/machine-api-operator/pkg/controller/machine"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure"
	"github.com/openshift/machine-api-provider-azure/pkg/cloud/azure/actuators"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	controllerclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	createEventAction   = "Create"
	updateEventAction   = "Update"
	deleteEventAction   = "Delete"
	noEventAction       = ""
	defaultRequeueAfter = 20 * time.Second
)

//+kubebuilder:rbac:groups=azureprovider.k8s.io,resources=azuremachineproviderconfigs;azuremachineproviderstatuses,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cluster.k8s.io,resources=machines;machines/status;machinedeployments;machinedeployments/status;machinesets;machinesets/status;machineclasses,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cluster.k8s.io,resources=clusters;clusters/status,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=nodes;events,verbs=get;list;watch;create;update;patch;delete

// Actuator is responsible for performing machine reconciliation.
type Actuator struct {
	coreClient    controllerclient.Client
	eventRecorder record.EventRecorder

	reconcilerBuilder func(scope *actuators.MachineScope) *Reconciler

	vmCacheMu sync.Mutex
	vmCache   map[string]*armcompute.VirtualMachine
}

// ActuatorParams holds parameter information for Actuator.
type ActuatorParams struct {
	CoreClient        controllerclient.Client
	EventRecorder     record.EventRecorder
	ReconcilerBuilder func(scope *actuators.MachineScope) *Reconciler
}

// NewActuator returns an actuator.
func NewActuator(params ActuatorParams) *Actuator {
	return &Actuator{
		coreClient:        params.CoreClient,
		eventRecorder:     params.EventRecorder,
		reconcilerBuilder: params.ReconcilerBuilder,
		vmCache:           make(map[string]*armcompute.VirtualMachine),
	}
}

// Set corresponding event based on error. It also returns the original error
// for convenience, so callers can do "return handleMachineError(...)".
func (a *Actuator) handleMachineError(machine *machinev1.Machine, err *machineapierrors.MachineError, eventAction string) error {
	if eventAction != noEventAction {
		a.eventRecorder.Eventf(machine, corev1.EventTypeWarning, "Failed"+eventAction, "%v: %v", err.Reason, err.Message)
	}

	klog.Errorf("Machine error: %v", err.Message)
	return err
}

// requeueAfterError returns a RequeueAfterError using the Azure Retry-After header
// when present, falling back to defaultRequeueAfter.
func requeueAfterError(err error) *machineapierrors.RequeueAfterError {
	if retryAfter, ok := azure.RetryAfter(err); ok {
		return &machineapierrors.RequeueAfterError{
			RequeueAfter: retryAfter,
		}
	}

	return &machineapierrors.RequeueAfterError{
		RequeueAfter: defaultRequeueAfter,
	}
}

func vmCacheKey(machine *machinev1.Machine) string {
	return machine.Namespace + "/" + machine.Name
}

func (a *Actuator) storeCachedVM(machine *machinev1.Machine, vm *armcompute.VirtualMachine) {
	a.vmCacheMu.Lock()
	defer a.vmCacheMu.Unlock()
	if a.vmCache == nil {
		a.vmCache = make(map[string]*armcompute.VirtualMachine)
	}
	a.vmCache[vmCacheKey(machine)] = vm
}

func (a *Actuator) popCachedVM(machine *machinev1.Machine) *armcompute.VirtualMachine {
	a.vmCacheMu.Lock()
	defer a.vmCacheMu.Unlock()
	key := vmCacheKey(machine)
	vm := a.vmCache[key]
	delete(a.vmCache, key)
	return vm
}

func (a *Actuator) deleteCachedVM(machine *machinev1.Machine) {
	a.vmCacheMu.Lock()
	defer a.vmCacheMu.Unlock()
	delete(a.vmCache, vmCacheKey(machine))
}

// Create creates a machine and is invoked by the machine controller.
func (a *Actuator) Create(ctx context.Context, machine *machinev1.Machine) error {
	klog.Infof("Creating machine %v", machine.Name)

	scope, err := actuators.NewMachineScope(actuators.MachineScopeParams{
		Machine:    machine,
		CoreClient: a.coreClient,
	})
	if err != nil {
		return a.handleMachineError(machine, machineapierrors.InvalidMachineConfiguration("failed to create machine %q scope: %v", machine.Name, err), createEventAction)

	}
	a.deleteCachedVM(machine)
	err = a.reconcilerBuilder(scope).Create(ctx)
	if err != nil {
		// We still want to persist on failure to update MachineStatus
		if err := scope.Persist(); err != nil {
			klog.Errorf("Error storing machine info: %v", err)
		}

		if azErr := azureerrors.IsResponseError(err); azErr != nil {
			// Any 4xx error that isn't invalid credentials or throttling (429) should be a terminal failure.
			// Invalid Credentials implies that the credentials expired between the scope creation and API calls,
			// this may happen when CCO is refreshing credentials simultaneously.
			// In this case we should retry as the credentials should be updated in the secret.
			if azErr.StatusCode >= 400 && azErr.StatusCode < 500 && !azure.InvalidCredentials(err) && !azure.IsTooManyRequests(err) {
				return a.handleMachineError(machine, machineapierrors.InvalidMachineConfiguration("failed to reconcile machine %q: %v", machine.Name, err), createEventAction)
			}
		}

		var machineErr *machineapierrors.MachineError
		if errors.As(err, &machineErr) {
			return a.handleMachineError(machine, machineapierrors.InvalidMachineConfiguration("failed to reconcile machine %q: %v", machine.Name, err), createEventAction)
		}

		a.handleMachineError(machine, machineapierrors.CreateMachine("failed to reconcile machine %qs: %v", machine.Name, err), createEventAction)

		return requeueAfterError(err)
	}

	if err := scope.Persist(); err != nil {
		return fmt.Errorf("error storing machine info: %v", err)
	}

	a.eventRecorder.Eventf(machine, corev1.EventTypeNormal, "Created", "Created machine %q", machine.Name)

	return nil
}

// Delete deletes a machine and is invoked by the Machine Controller.
func (a *Actuator) Delete(ctx context.Context, machine *machinev1.Machine) error {
	klog.Infof("Deleting machine %v", machine.Name)

	scope, err := actuators.NewMachineScope(actuators.MachineScopeParams{
		Machine:    machine,
		CoreClient: a.coreClient,
	})
	if err != nil {
		return a.handleMachineError(machine, machineapierrors.DeleteMachine("failed to create machine %q scope: %v", machine.Name, err), deleteEventAction)
	}

	a.deleteCachedVM(machine)
	err = a.reconcilerBuilder(scope).Delete(ctx)
	if err != nil {
		// We still want to persist on failure to update MachineStatus
		if err := scope.Persist(); err != nil {
			klog.Errorf("Error storing machine info: %v", err)
		}
		a.handleMachineError(machine, machineapierrors.DeleteMachine("failed to delete machine %q: %v", machine.Name, err), deleteEventAction)
		return requeueAfterError(err)
	}

	if err := scope.Persist(); err != nil {
		return fmt.Errorf("error storing machine info: %v", err)
	}

	a.eventRecorder.Eventf(machine, corev1.EventTypeNormal, "Deleted", "Deleted machine %q", machine.Name)

	return nil
}

// Update updates a machine and is invoked by the Machine Controller.
// If the Update attempts to mutate any immutable state, the method will error
// and no updates will be performed.
func (a *Actuator) Update(ctx context.Context, machine *machinev1.Machine) error {
	klog.Infof("Updating machine %v", machine.Name)

	scope, err := actuators.NewMachineScope(actuators.MachineScopeParams{
		Machine:    machine,
		CoreClient: a.coreClient,
	})
	if err != nil {
		return a.handleMachineError(machine, machineapierrors.UpdateMachine("failed to create machine %q scope: %v", machine.Name, err), updateEventAction)
	}

	reconciler := a.reconcilerBuilder(scope)
	reconciler.vm = a.popCachedVM(machine)
	err = reconciler.Update(ctx)
	if err != nil {
		// We still want to persist on failure to update MachineStatus
		if err := scope.Persist(); err != nil {
			klog.Errorf("Error storing machine info: %v", err)
		}
		a.handleMachineError(machine, machineapierrors.UpdateMachine("failed to update machine %q: %v", machine.Name, err), updateEventAction)
		return requeueAfterError(err)
	}

	previousResourceVersion := scope.Machine.ResourceVersion

	if err := scope.Persist(); err != nil {
		return fmt.Errorf("error storing machine info: %v", err)
	}

	// Create event only if machine object was modified
	if previousResourceVersion != scope.Machine.ResourceVersion {
		a.eventRecorder.Eventf(machine, corev1.EventTypeNormal, "Updated", "Updated machine %q. State: %s", machine.Name, ptr.Deref(scope.MachineStatus.VMState, "<not set>"))
	}

	// If a VM fails to provision we want to mark it as terminally failed.
	// However, if Azure marks it failed after it has reached a running
	// state we want to be cautious, as it may be running a workload. There is a high chance that an error is:
	// - transient (e.g. cloud maintainance)
	// - unrelated (e.g. a detach failure from the CSI driver)
	// Consequently, we deliberately never mark a VM as Failed after it has
	// reached a running state, unless it has been deleted.
	//
	// Here we mark a Failed VM as terminally failed only if it is not yet
	// running. Otherwise we allow the controller to continue retrying.
	//
	// See:
	// - https://redhat.atlassian.net/browse/OCPBUGS-85416
	// - https://redhat.atlassian.net/browse/OCPBUGS-10762
	//
	// NOTES:
	// - We treat no Phase as equivalent to Provisioning.
	// - scope.Persist() writes Azure-specific state. We deliberately set the
	//   failed state after that to allow the MAO harness to persist the Failed
	//   state consistently.
	switch ptr.Deref(machine.Status.Phase, machinev1.PhaseProvisioning) {
	case machinev1.PhaseProvisioning, machinev1.PhaseProvisioned:
		if ptr.Deref(scope.MachineStatus.VMState, "") == machinev1.VMStateFailed {
			machine.Status.Phase = ptr.To(machinev1.PhaseFailed)

			klog.Errorf("vm for machine %s has unexpected 'Failed' provisioning state", machine.GetName())
			return machineapierrors.CreateMachine("vm has unexpected 'Failed' provisioning state")
		}
	}

	return nil
}

// Exists test for the existence of a machine and is invoked by the Machine Controller
func (a *Actuator) Exists(ctx context.Context, machine *machinev1.Machine) (bool, error) {
	klog.Infof("%s: actuator checking if machine exists", machine.GetName())

	scope, err := actuators.NewMachineScope(actuators.MachineScopeParams{
		Machine:    machine,
		CoreClient: a.coreClient,
	})
	if err != nil {
		return false, fmt.Errorf("failed to create scope: %+v", err)
	}

	reconciler := a.reconcilerBuilder(scope)
	isExists, err := reconciler.Exists(ctx)
	if err != nil {
		a.deleteCachedVM(machine)
		klog.Errorf("failed to check machine %s exists: %v", machine.Name, err)
		if azure.IsTooManyRequests(err) {
			return false, requeueAfterError(err)
		}
		return isExists, err
	}

	if isExists && machine.DeletionTimestamp.IsZero() && reconciler.vm != nil {
		a.storeCachedVM(machine, reconciler.vm)
	} else {
		a.deleteCachedVM(machine)
	}

	return isExists, nil
}
