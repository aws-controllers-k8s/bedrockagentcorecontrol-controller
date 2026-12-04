// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package memory

import (
	"context"
	"encoding/json"
	"errors"

	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackrtlog "github.com/aws-controllers-k8s/runtime/pkg/runtime/log"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
	svcsdktypes "github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol/types"
)

// Resource-based policy support for Memory.
//
// CreateMemory has no policy parameter, so the policy is managed with the
// separate PutResourcePolicy / GetResourcePolicy / DeleteResourcePolicy APIs
// once the Memory exists.
//
// AgentCore requires the Resource element of every statement to be the exact
// ARN of the Memory, and that ARN contains a service-generated suffix
// (e.g. memory/my_memory-AbC123xYz) that is unknown until the Memory is created.
// To allow declaring the policy in the same manifest as the Memory, statements
// without a Resource (or NotResource) element get the Memory ARN injected
// before the policy is sent and before it is compared. Statements that declare
// a Resource are sent unchanged.
//
// Semantics of Spec.ResourcePolicy:
//   - nil: not managed. A policy set outside the controller is neither
//     deleted nor written into the spec.
//   - "": the policy is removed with DeleteResourcePolicy.
//   - JSON: applied with PutResourcePolicy once the Memory is ACTIVE.

// injectResourceARN returns the policy with the Memory ARN set as the Resource
// of every statement that declares neither Resource nor NotResource. Statement
// may be a single object or a list, as in IAM. If the document cannot be
// parsed it is returned unchanged so that AgentCore reports the validation
// error to the user.
func injectResourceARN(policy string, resourceARN string) string {
	if policy == "" || resourceARN == "" {
		return policy
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		return policy
	}
	changed := false
	inject := func(stmt any) {
		m, ok := stmt.(map[string]any)
		if !ok {
			return
		}
		_, hasResource := m["Resource"]
		_, hasNotResource := m["NotResource"]
		if !hasResource && !hasNotResource {
			m["Resource"] = resourceARN
			changed = true
		}
	}
	switch stmts := doc["Statement"].(type) {
	case []any:
		for _, s := range stmts {
			inject(s)
		}
	case map[string]any:
		inject(stmts)
	}
	if !changed {
		return policy
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return policy
	}
	return string(out)
}

// resourcePoliciesEqual reports whether two policies are semantically equal
// after injecting the Memory ARN into statements without a Resource.
func resourcePoliciesEqual(a, b, resourceARN string) bool {
	equal, err := ackcompare.IAMPolicyDocumentEqual(
		injectResourceARN(a, resourceARN),
		injectResourceARN(b, resourceARN),
	)
	return err == nil && equal
}

// memoryARN returns the ARN of the Memory, or "" if it is not known yet.
func memoryARN(r *resource) string {
	if r == nil || r.ko.Status.ACKResourceMetadata == nil || r.ko.Status.ACKResourceMetadata.ARN == nil {
		return ""
	}
	return string(*r.ko.Status.ACKResourceMetadata.ARN)
}

// getResourcePolicy returns the resource-based policy attached to the Memory,
// or nil when no policy is attached.
func (rm *resourceManager) getResourcePolicy(
	ctx context.Context,
	resourceARN string,
) (*string, error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.getResourcePolicy")
	defer func() { exit(nil) }()

	resp, err := rm.sdkapi.GetResourcePolicy(ctx, &svcsdk.GetResourcePolicyInput{
		ResourceArn: &resourceARN,
	})
	rm.metrics.RecordAPICall("GET", "GetResourcePolicy", err)
	if err != nil {
		// GetMemory already succeeded before this call, so a not-found error
		// here means the Memory has no resource policy attached.
		var notFound *svcsdktypes.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return nil, nil
		}
		return nil, err
	}
	if resp.Policy == nil || *resp.Policy == "" {
		return nil, nil
	}
	return resp.Policy, nil
}

// observedResourcePolicy returns the value to store in the observed
// Spec.ResourcePolicy. When the policy read from AWS is semantically equal to
// the declared one (after ARN injection), the declared text is kept so that
// the controller does not rewrite the user's spec (which would also cause
// endless drift in GitOps tools). When the policy is not declared, nil is
// returned. Otherwise the AWS value is returned.
func observedResourcePolicy(declared, observed *string, resourceARN string) *string {
	// Not declared: not managed. Do not surface a policy set outside the
	// controller (e.g. in the console), otherwise the runtime would write it
	// into the CR spec and the controller would start managing it. This
	// matches the observable behaviour of sqs-controller for an undeclared
	// Queue.policy (left in AWS, not written into the spec).
	if declared == nil {
		return nil
	}
	if *declared != "" && observed != nil &&
		resourcePoliciesEqual(*declared, *observed, resourceARN) {
		return declared
	}
	if *declared == "" && observed == nil {
		return declared
	}
	return observed
}

// syncResourcePolicy reconciles the resource-based policy of the Memory with
// the desired state.
func (rm *resourceManager) syncResourcePolicy(
	ctx context.Context,
	desired *resource,
	latest *resource,
) (err error) {
	rlog := ackrtlog.FromContext(ctx)
	exit := rlog.Trace("rm.syncResourcePolicy")
	defer func() { exit(err) }()

	desiredPolicy := desired.ko.Spec.ResourcePolicy
	if desiredPolicy == nil {
		return nil
	}
	resourceARN := memoryARN(latest)

	if *desiredPolicy == "" {
		_, err = rm.sdkapi.DeleteResourcePolicy(ctx, &svcsdk.DeleteResourcePolicyInput{
			ResourceArn: &resourceARN,
		})
		rm.metrics.RecordAPICall("DELETE", "DeleteResourcePolicy", err)
		if err != nil {
			var notFound *svcsdktypes.ResourceNotFoundException
			if errors.As(err, &notFound) {
				return nil
			}
		}
		return err
	}

	policy := injectResourceARN(*desiredPolicy, resourceARN)
	_, err = rm.sdkapi.PutResourcePolicy(ctx, &svcsdk.PutResourcePolicyInput{
		ResourceArn: &resourceARN,
		Policy:      &policy,
	})
	rm.metrics.RecordAPICall("UPDATE", "PutResourcePolicy", err)
	return err
}

// compareResourcePolicy adds a difference at Spec.ResourcePolicy when the
// desired policy is set and is not semantically equal to the latest policy.
// A nil desired policy is not managed and never produces a difference. An
// empty desired policy is equal to "no policy attached".
func compareResourcePolicy(
	delta *ackcompare.Delta,
	a *resource,
	b *resource,
) {
	const fieldPath = "Spec.ResourcePolicy"
	desired := a.ko.Spec.ResourcePolicy
	latest := b.ko.Spec.ResourcePolicy
	if desired == nil {
		return
	}
	latestEmpty := latest == nil || *latest == ""
	if *desired == "" {
		if !latestEmpty {
			delta.Add(fieldPath, desired, latest)
		}
		return
	}
	if latestEmpty {
		delta.Add(fieldPath, desired, latest)
		return
	}
	resourceARN := memoryARN(b)
	if resourceARN == "" {
		resourceARN = memoryARN(a)
	}
	if !resourcePoliciesEqual(*desired, *latest, resourceARN) {
		delta.Add(fieldPath, desired, latest)
	}
}
