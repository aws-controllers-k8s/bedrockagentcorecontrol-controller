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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	svcapitypes "github.com/aws-controllers-k8s/bedrockagentcorecontrol-controller/apis/v1alpha1"
	ackv1alpha1 "github.com/aws-controllers-k8s/runtime/apis/core/v1alpha1"
	ackcompare "github.com/aws-controllers-k8s/runtime/pkg/compare"
	ackmetrics "github.com/aws-controllers-k8s/runtime/pkg/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	svcsdk "github.com/aws/aws-sdk-go-v2/service/bedrockagentcorecontrol"
)

const testMemoryARN = "arn:aws:bedrock-agentcore:us-west-2:123456789012:memory/probe-abc"

const policyA = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:role/reader"},"Action":["bedrock-agentcore:GetMemory"],"Resource":"` + testMemoryARN + `"}]}`

// Same as policyA but with different formatting and Action as a scalar.
const policyAEquivalent = `{
  "Statement": [
    {
      "Resource": "` + testMemoryARN + `",
      "Action": "bedrock-agentcore:GetMemory",
      "Principal": {"AWS": "arn:aws:iam::111122223333:role/reader"},
      "Effect": "Allow"
    }
  ],
  "Version": "2012-10-17"
}`

// Same grant as policyA but without Resource: the controller injects the ARN.
const policyANoResource = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:role/reader"},"Action":["bedrock-agentcore:GetMemory"]}]}`

const policyB = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111122223333:role/writer"},"Action":["bedrock-agentcore:CreateEvent"],"Resource":"` + testMemoryARN + `"}]}`

type fakeMemoryAPI struct {
	t            *testing.T
	policy       *string
	getDenied    bool
	puts         []string
	deletes      int
	memoryWrites int
}

func (f *fakeMemoryAPI) handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasPrefix(r.URL.Path, "/resourcepolicy/"):
		if !strings.Contains(r.URL.RawPath+r.URL.Path, "memory") {
			f.t.Errorf("resource policy requested for wrong ARN: %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodGet:
			if f.getDenied {
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"__type":"AccessDeniedException","message":"denied"}`))
				return
			}
			if f.policy == nil {
				w.Header().Set("x-amzn-errortype", "ResourceNotFoundException")
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"__type":"ResourceNotFoundException","message":"no policy"}`))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"policy": *f.policy})
		case http.MethodPut:
			var in struct {
				Policy string `json:"policy"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				f.t.Error(err)
			}
			f.puts = append(f.puts, in.Policy)
			p := in.Policy
			f.policy = &p
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"policy": in.Policy})
		case http.MethodDelete:
			f.deletes++
			f.policy = nil
			w.WriteHeader(http.StatusNoContent)
		default:
			f.t.Errorf("unexpected resource policy method %s", r.Method)
		}
	case strings.HasPrefix(r.URL.Path, "/tags/"):
		json.NewEncoder(w).Encode(map[string]any{"tags": map[string]string{}})
	default:
		if r.Method != http.MethodGet {
			f.memoryWrites++
		}
		json.NewEncoder(w).Encode(map[string]any{
			"memory": map[string]any{
				"arn":                 testMemoryARN,
				"id":                  "probe-abc",
				"name":                "probe",
				"eventExpiryDuration": 30,
				"status":              "ACTIVE",
				"createdAt":           1700000000,
				"updatedAt":           1700000000,
			},
		})
	}
}

func newTestManager(t *testing.T, f *fakeMemoryAPI) (*resourceManager, func()) {
	f.t = t
	server := httptest.NewServer(http.HandlerFunc(f.handler))
	rm := &resourceManager{
		metrics: ackmetrics.NewMetrics("memory-resource-policy-test"),
		sdkapi: svcsdk.NewFromConfig(
			aws.Config{Region: "us-west-2", Credentials: aws.AnonymousCredentials{}, RetryMaxAttempts: 1},
			func(o *svcsdk.Options) { o.BaseEndpoint = aws.String(server.URL) },
		),
	}
	return rm, server.Close
}

func newDesiredMemory(policy *string) *resource {
	arn := ackv1alpha1.AWSResourceName(testMemoryARN)
	ko := &svcapitypes.Memory{}
	ko.Spec.Name = aws.String("probe")
	ko.Spec.EventExpiryDuration = aws.Int64(30)
	ko.Spec.ResourcePolicy = policy
	ko.Status.ID = aws.String("probe-abc")
	ko.Status.ACKResourceMetadata = &ackv1alpha1.ResourceMetadata{ARN: &arn}
	return &resource{ko: ko}
}

func TestMemoryResourcePolicyReconciliation(t *testing.T) {
	cases := []struct {
		name      string
		desired   *string
		actual    *string
		wantDelta bool
		wantPuts  []string
		// wantPutsEquivalent compares the PutResourcePolicy body semantically.
		wantPutsEquivalent []string
		wantDeletes        int
		wantFinalNil       bool
	}{
		{name: "unmanaged keeps console policy in AWS and out of spec", desired: nil, actual: aws.String(policyA)},
		{name: "unmanaged without policy", desired: nil, actual: nil},
		{name: "attach new policy", desired: aws.String(policyA), actual: nil, wantDelta: true, wantPuts: []string{policyA}},
		{name: "semantically equal policy is not rewritten", desired: aws.String(policyAEquivalent), actual: aws.String(policyA)},
		{name: "changed policy is replaced", desired: aws.String(policyB), actual: aws.String(policyA), wantDelta: true, wantPuts: []string{policyB}},
		{name: "empty string removes policy", desired: aws.String(""), actual: aws.String(policyA), wantDelta: true, wantDeletes: 1, wantFinalNil: true},
		{name: "empty string without policy is a no-op", desired: aws.String(""), actual: nil},
		{name: "missing Resource gets the memory ARN", desired: aws.String(policyANoResource), actual: nil, wantDelta: true, wantPutsEquivalent: []string{policyA}},
		{name: "missing Resource equal to stored policy is not rewritten", desired: aws.String(policyANoResource), actual: aws.String(policyA)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := &fakeMemoryAPI{policy: tc.actual}
			rm, done := newTestManager(t, f)
			defer done()

			desired := newDesiredMemory(tc.desired)
			latest, err := rm.sdkFind(ctx, desired)
			if err != nil {
				t.Fatal(err)
			}
			if tc.desired == nil {
				if latest.ko.Spec.ResourcePolicy != nil {
					t.Fatalf("undeclared policy must not be surfaced into the spec, got %q", *latest.ko.Spec.ResourcePolicy)
				}
			} else if tc.actual == nil && latest.ko.Spec.ResourcePolicy != nil && *latest.ko.Spec.ResourcePolicy != "" {
				t.Fatalf("observed a policy that AWS does not have: %q", *latest.ko.Spec.ResourcePolicy)
			} else if tc.actual != nil && (latest.ko.Spec.ResourcePolicy == nil ||
				!resourcePoliciesEqual(*latest.ko.Spec.ResourcePolicy, *tc.actual, testMemoryARN)) {
				t.Fatalf("observed policy does not match AWS: got %v want %q", latest.ko.Spec.ResourcePolicy, *tc.actual)
			}

			delta := newResourceDelta(desired, latest)
			if got := delta.DifferentAt("Spec.ResourcePolicy"); got != tc.wantDelta {
				t.Fatalf("DifferentAt(Spec.ResourcePolicy) = %v, want %v", got, tc.wantDelta)
			}
			if !tc.wantDelta {
				return
			}
			if delta.DifferentExcept("Spec.ResourcePolicy") {
				t.Fatalf("unexpected differences besides ResourcePolicy: %v", delta.Differences)
			}
			if _, err := rm.sdkUpdate(ctx, desired, latest, delta); err != nil {
				t.Fatal(err)
			}
			if f.memoryWrites != 0 {
				t.Errorf("policy-only change must not call UpdateMemory, got %d writes", f.memoryWrites)
			}
			if tc.wantPutsEquivalent != nil {
				if len(f.puts) != len(tc.wantPutsEquivalent) {
					t.Fatalf("PutResourcePolicy calls = %d, want %d", len(f.puts), len(tc.wantPutsEquivalent))
				}
				for i := range f.puts {
					if eq, err := ackcompare.IAMPolicyDocumentEqual(f.puts[i], tc.wantPutsEquivalent[i]); err != nil || !eq {
						t.Errorf("PutResourcePolicy body = %q, want equivalent to %q", f.puts[i], tc.wantPutsEquivalent[i])
					}
				}
			} else {
				if len(f.puts) != len(tc.wantPuts) {
					t.Fatalf("PutResourcePolicy calls = %d, want %d", len(f.puts), len(tc.wantPuts))
				}
				for i := range f.puts {
					if f.puts[i] != tc.wantPuts[i] {
						t.Errorf("PutResourcePolicy body = %q, want %q", f.puts[i], tc.wantPuts[i])
					}
				}
			}
			if f.deletes != tc.wantDeletes {
				t.Errorf("DeleteResourcePolicy calls = %d, want %d", f.deletes, tc.wantDeletes)
			}
			if tc.wantFinalNil && f.policy != nil {
				t.Errorf("policy still attached after delete")
			}

			// After the sync, a fresh read must converge (no further delta).
			again, err := rm.sdkFind(ctx, desired)
			if err != nil {
				t.Fatal(err)
			}
			if newResourceDelta(desired, again).DifferentAt("Spec.ResourcePolicy") {
				t.Errorf("resource policy did not converge after sync")
			}
		})
	}
}

func TestMemoryResourcePolicyWaitsForActive(t *testing.T) {
	f := &fakeMemoryAPI{}
	rm, done := newTestManager(t, f)
	defer done()

	ctx := context.Background()
	desired := newDesiredMemory(aws.String(policyA))
	latest, err := rm.sdkFind(ctx, desired)
	if err != nil {
		t.Fatal(err)
	}
	latest.ko.Status.Status = aws.String("CREATING")
	delta := newResourceDelta(desired, latest)
	if !delta.DifferentAt("Spec.ResourcePolicy") {
		t.Fatal("expected a resource policy delta")
	}
	if _, err := rm.sdkUpdate(ctx, desired, latest, delta); err == nil {
		t.Fatal("expected a requeue while the memory is not ACTIVE")
	}
	if len(f.puts) != 0 {
		t.Fatalf("PutResourcePolicy must not be called before ACTIVE, got %d calls", len(f.puts))
	}
}

func TestMemoryResourcePolicyReadFailurePropagates(t *testing.T) {
	f := &fakeMemoryAPI{getDenied: true}
	rm, done := newTestManager(t, f)
	defer done()

	latest, err := rm.sdkFind(context.Background(), newDesiredMemory(nil))
	if err == nil || latest != nil {
		t.Fatal("GetResourcePolicy failure must not yield an observed resource")
	}
}

func TestInjectResourceARN(t *testing.T) {
	arn := testMemoryARN
	cases := []struct {
		name string
		in   string
		want string // compared semantically; "" means unchanged input
	}{
		{name: "list without Resource", in: policyANoResource, want: policyA},
		{name: "single statement object", in: `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:GetMemory"}}`,
			want: `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:GetMemory","Resource":"` + arn + `"}}`},
		{name: "explicit Resource is kept", in: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:GetMemory","Resource":"arn:aws:bedrock-agentcore:us-west-2:123456789012:memory/other"}]}`},
		{name: "NotResource is kept", in: `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"*","NotResource":"x"}]}`},
		{name: "mixed statements", in: `{"Version":"2012-10-17","Statement":[{"Sid":"a","Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:GetMemory"},{"Sid":"b","Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:ListEvents","Resource":"` + arn + `"}]}`,
			want: `{"Version":"2012-10-17","Statement":[{"Sid":"a","Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:GetMemory","Resource":"` + arn + `"},{"Sid":"b","Effect":"Allow","Principal":"*","Action":"bedrock-agentcore:ListEvents","Resource":"` + arn + `"}]}`},
		{name: "invalid JSON is passed through", in: `not json`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := injectResourceARN(tc.in, arn)
			if tc.want == "" {
				if got != tc.in {
					t.Fatalf("expected input unchanged, got %q", got)
				}
				return
			}
			if eq, err := ackcompare.IAMPolicyDocumentEqual(got, tc.want); err != nil || !eq {
				t.Fatalf("got %q, want equivalent to %q (err=%v)", got, tc.want, err)
			}
		})
	}
	if got := injectResourceARN(policyANoResource, ""); got != policyANoResource {
		t.Fatalf("without a known ARN the policy must be unchanged, got %q", got)
	}
}

// The declared text must be kept when it matches AWS, so the controller does
// not rewrite the user's spec (GitOps drift).
func TestObservedResourcePolicyKeepsDeclaredText(t *testing.T) {
	declared := aws.String(policyANoResource)
	got := observedResourcePolicy(declared, aws.String(policyA), testMemoryARN)
	if got != declared {
		t.Fatalf("expected declared text to be kept, got %q", aws.ToString(got))
	}
	got = observedResourcePolicy(declared, aws.String(policyB), testMemoryARN)
	if aws.ToString(got) != policyB {
		t.Fatalf("expected AWS value on real drift, got %q", aws.ToString(got))
	}
	got = observedResourcePolicy(nil, aws.String(policyA), testMemoryARN)
	if got != nil {
		t.Fatalf("undeclared policy must not be surfaced into the spec, got %q", aws.ToString(got))
	}
}
