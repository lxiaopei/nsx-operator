// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
)

type batchMappingFunc func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error)

func (f batchMappingFunc) ReconcileBatchWithCheckpoint(ctx context.Context, uid types.UID, plans []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
	return f(ctx, uid, plans, checkpoint)
}

func TestNamespaceExecuteWaitsForReservationCoverageBeforeHandoff(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2}}
	batch.Spec.Action = api.ActionExecute
	batch.Spec.Namespaces = []string{"tenant", "second-tenant"}
	status := &api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning}
	plans := []vdnmapping.VDNPlan{{SourceName: "vdn"}}
	batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: *status}
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, 2, true)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "tenant", UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, pod,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "second-tenant"}}).Build()
	handoffs := 0
	state := NamespaceCutoverState{Prepared: true}
	handler := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		ApprovedPlans: func(context.Context, types.UID, int64) ([]vdnmapping.VDNPlan, error) {
			return plans, nil
		},
		Mappings: batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
			return map[string]vdnmapping.Preparation{"vdn": {Ready: true}}, nil
		}),
		ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
			return state, nil
		},
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
			handoffs++
			return Result{Outcome: OutcomeInProgress}, nil
		}),
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionExecute}: handler}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: batch.Generation, Status: status}
	result, err := engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 0, handoffs)
	require.Equal(t, "ReservationsPending", meta.FindStatusCondition(status.Conditions, "StagedReservationsReady").Reason)

	require.NoError(t, kube.Delete(ctx, pod))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, handoffs)
	require.True(t, meta.IsStatusConditionTrue(status.Conditions, "StagedReservationsReady"))

	state.SwitchingNamespaces = []string{"tenant"}
	require.NoError(t, kube.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "post-switch", Namespace: "tenant", UID: "new-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.11"}}))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, handoffs, "resume follows observed switch state")

	require.NoError(t, kube.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "before-switch", Namespace: "second-tenant", UID: "pending-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.12"}}))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, handoffs, "a started switch never bypasses the gate for another namespace")

	cause := errors.New("frontend VPC is unavailable")
	handler.ReadState = func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
		return NamespaceCutoverState{}, cause
	}
	engine.Handlers[Key{Namespaces, api.ActionExecute}] = handler
	_, err = engine.Reconcile(ctx, req)
	require.ErrorIs(t, err, cause)
	stage := meta.FindStatusCondition(status.Conditions, "StagedReservationsReady")
	require.Equal(t, "PreparationCheckFailed", stage.Reason)
	ready := meta.FindStatusCondition(status.Conditions, "Ready")
	require.Equal(t, "ActionFailed", ready.Reason)
	require.ErrorContains(t, err, "verifying provider and preparation state")
	require.Contains(t, ready.Message, cause.Error())
	require.Equal(t, 2, handoffs)

	require.NoError(t, kube.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "before-switch", Namespace: "second-tenant"}}))
	handler.ReadState = func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
		// Invalidate the checkpoint after the initial read but before handoff.
		batch.Status.ActionGeneration = 1
		require.NoError(t, kube.Status().Update(ctx, batch))
		return state, nil
	}
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "has no active checkpoint")
	require.False(t, meta.IsStatusConditionTrue(status.Conditions, "StagedReservationsReady"))
	require.Equal(t, 2, handoffs, "a stale checkpoint cannot resume provider cutover")

	batch.Status.ActionGeneration = 2
	require.NoError(t, kube.Status().Update(ctx, batch))
	handler.ReadState = func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
		return state, nil
	}
	mappingFailure := errors.New("temporary NSX read failure")
	handler.Mappings = batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
		return nil, mappingFailure
	})
	_, err = handler.Reconcile(ctx, req)
	require.ErrorIs(t, err, mappingFailure)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, workflowPlanCondition), "transient reads must preserve the cutover checkpoint")
	require.Equal(t, 2, handoffs, "a pending switch still requires live mapping readiness")
	require.NoError(t, kube.Status().Update(ctx, batch))
	state.SwitchingNamespaces = batch.Spec.Namespaces
	handler.ApprovedPlans = func(context.Context, types.UID, int64) ([]vdnmapping.VDNPlan, error) {
		t.Fatal("all namespaces have started provider cutover")
		return nil, nil
	}
	_, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 3, handoffs)

	live := batch.DeepCopy()
	setWorkflowPlanCheckpoint(&live.Status.TransitionStatus, 2, false)
	require.NoError(t, kube.Status().Update(ctx, live))
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "without a live verified VDN checkpoint")
	require.Equal(t, 3, handoffs)
}

func TestNamespaceExecuteCheckpointsGroupedWorkflowsBeforeUsingThem(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	plans := []vdnmapping.VDNPlan{{SourceName: "first"}, {SourceName: "second"}}
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning},
		},
	}
	batch.Spec.Action = api.ActionExecute
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch).Build()
	calls, approvalReads := 0, 0
	var approvalErr error
	h := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		ApprovedPlans: func(_ context.Context, uid types.UID, evaluateGeneration int64) ([]vdnmapping.VDNPlan, error) {
			require.Equal(t, batch.UID, uid)
			require.EqualValues(t, 1, evaluateGeneration)
			approvalReads++
			return plans, approvalErr
		},
		Mappings: batchMappingFunc(func(_ context.Context, uid types.UID, _ []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
			calls++
			require.Equal(t, batch.UID, uid)
			first, err := checkpoint("shared-workflow")
			require.NoError(t, err)
			second, err := checkpoint("shared-workflow")
			require.NoError(t, err)
			require.Equal(t, calls > 1, first, "a workflow must be in the prior status before use")
			require.Equal(t, first, second)
			extra, err := checkpoint("extra-workflow")
			require.NoError(t, err)
			require.Equal(t, first, extra)
			return map[string]vdnmapping.Preparation{
				"first":  {Ready: first && extra, WorkflowIDs: map[string]string{"dvpg-a": "shared-workflow", "dvpg-b": "extra-workflow"}},
				"second": {Ready: second, WorkflowIDs: map[string]string{"dvpg-a": "shared-workflow"}},
			}, nil
		}),
	}
	ready, err := h.prepareMappings(ctx, batch, 2)
	require.NoError(t, err)
	require.False(t, ready)
	require.Zero(t, calls, "the readiness condition must be persisted before mapping calls")
	require.NoError(t, kube.Status().Update(ctx, batch))
	for i := range 3 {
		ready, err := h.prepareMappings(ctx, batch, 2)
		require.NoError(t, err)
		require.Equal(t, i == 2, ready)
		ids, readErr := vdnWorkflowIDs(batch.Status.NSXWorkflows)
		require.NoError(t, readErr)
		require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
		require.ElementsMatch(t, []api.NSXWorkflowStatus{
			{VDNName: "first", WorkflowIDs: []string{"extra-workflow", "shared-workflow"}},
			{VDNName: "second", WorkflowIDs: []string{"shared-workflow"}},
		}, batch.Status.NSXWorkflows)
		require.Equal(t, i > 0, meta.IsStatusConditionTrue(batch.Status.Conditions, workflowPlanCondition))
		require.NoError(t, kube.Status().Update(ctx, batch))
	}

	h.Mappings = batchMappingFunc(func(_ context.Context, _ types.UID, _ []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
		persisted, err := checkpoint("untracked-workflow")
		require.False(t, persisted)
		return nil, err
	})
	_, err = h.prepareMappings(ctx, batch, 2)
	require.ErrorContains(t, err, "not recorded in verified namespace preparation")
	ids, readErr := vdnWorkflowIDs(batch.Status.NSXWorkflows)
	require.NoError(t, readErr)
	require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, workflowPlanCondition))

	approvalErr = errors.New("approved snapshot is unavailable")
	h.Mappings = batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
		t.Fatal("mapping preparation must wait for the exact approved snapshot")
		return nil, nil
	})
	_, err = h.prepareMappings(ctx, batch, 2)
	require.ErrorIs(t, err, approvalErr)
	require.Equal(t, 3, calls)
	require.Equal(t, 5, approvalReads, "each preparation retry must use the same approval key")
	ids, readErr = vdnWorkflowIDs(batch.Status.NSXWorkflows)
	require.NoError(t, readErr)
	require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
}
