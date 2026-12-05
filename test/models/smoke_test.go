package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cond := func(s ...string) Evidence { return Evidence{Conditions: s} }
	logs := func(s ...string) Evidence { return Evidence{Logs: s} }
	for _, tc := range []struct {
		name     string
		evidence Evidence
		timedOut bool
		want     FailureClass
	}{
		// model_unavailable: provider reports an unknown, retired or undeployed
		// model, or one the account is not entitled to.
		{"openai unknown model", cond("Agent error: Error code: 404 - {'error': {'message': 'The model `gpt-9` does not exist or you do not have access to it.', 'type': 'invalid_request_error', 'code': 'model_not_found'}}"), false, FailureModelUnavailable},
		{"azure missing deployment", cond("Error code: 404 - {'error': {'code': 'DeploymentNotFound', 'message': 'The API deployment for this resource does not exist.'}}"), false, FailureModelUnavailable},
		{"anthropic unknown model", cond("Error code: 404 - {'type': 'error', 'error': {'type': 'not_found_error', 'message': 'model: claude-x'}}"), false, FailureModelUnavailable},
		{"vertex claude", cond("Error code: 404 - {'error': {'code': 404, 'message': 'Publisher Model `projects/p/locations/global/publishers/anthropic/models/claude-x` not found.', 'status': 'NOT_FOUND'}}"), false, FailureModelUnavailable},
		{"vertex gemini", cond("404 NOT_FOUND. {'error': {'code': 404, 'message': 'Publisher Model `projects/p/locations/global/publishers/google/models/gemini-x` was not found or your project does not have access to it.'}}"), false, FailureModelUnavailable},
		{"bedrock invalid id", cond("An error occurred (ValidationException) when calling the Converse operation: The provided model identifier is invalid."), false, FailureModelUnavailable},
		{"openai project without model access", cond("phase Failed: SandboxFailed: Agent error: Error code: 403 - Project `proj_x` does not have access to model `gpt-6.1-terra`"), false, FailureModelUnavailable},
		{"bedrock no model access", cond("AccessDeniedException: You don't have access to the model with the specified model ID."), false, FailureModelUnavailable},
		{"retired model", cond("Error code: 404 - The model `gpt-4-0314` has been deprecated"), false, FailureModelUnavailable},
		{"end of life", cond("ResourceNotFoundException: This model version has reached the end of its life."), false, FailureModelUnavailable},
		// Real sandbox log line (openai route, project without model access).
		{"sdk exception in logs", logs("INFO httpx: HTTP Request: POST https://api.openai.com/v1/responses \"HTTP/1.1 403 Forbidden\"\nopenai.PermissionDeniedError: Error code: 403 - Project `proj_x` does not have access to model `gpt-6.1-terra`"), false, FailureModelUnavailable},

		// credentials: authentication or authorization failure.
		{"openai bad key", cond("Error code: 401 - {'error': {'message': 'Incorrect API key provided: sk-...', 'code': 'invalid_api_key'}}"), false, FailureCredentials},
		{"azure bad key", cond("Error code: 401 - {'error': {'code': '401', 'message': 'Access denied due to invalid subscription key or wrong API endpoint.'}}"), false, FailureCredentials},
		{"anthropic bad key", cond("Error code: 401 - {'type': 'error', 'error': {'type': 'authentication_error', 'message': 'invalid x-api-key'}}"), false, FailureCredentials},
		{"vertex permission", cond("Error code: 403 - {'error': {'code': 403, 'message': \"Permission 'aiplatform.endpoints.predict' denied\", 'status': 'PERMISSION_DENIED'}}"), false, FailureCredentials},
		{"bedrock bad token", cond("An error occurred (UnrecognizedClientException) when calling the Converse operation: The security token included in the request is invalid."), false, FailureCredentials},
		// Real sandbox log lines (openai route, revoked key).
		{"httpx and sdk lines in logs", logs("INFO httpx: HTTP Request: POST https://api.openai.com/v1/responses \"HTTP/1.1 401 Unauthorized\"\nINFO lightspeed_agentic.providers.deepagents: [provider:usage] partial=true error_type=OpenAIAuthenticationError\nopenai.AuthenticationError: Error code: 401 - Incorrect API key provided"), false, FailureCredentials},

		// Provider evidence wins over the deadline.
		{"401 retries until timeout", logs(`INFO httpx: HTTP Request: POST https://api.anthropic.com/v1/messages "HTTP/1.1 401 Unauthorized"`, "retrying"), true, FailureCredentials},
		{"timeout without evidence", logs("Analyzing", "[provider:run] tool_use: execute"), true, FailureTimeout},

		// product: anything else, including API incompatibilities (OLS-4931).
		{"azure reasoning_effort 400", cond("Agent error: Error code: 400 - Function tools with reasoning_effort are not supported for gpt-6-luna in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."), false, FailureProduct},
		{"sandbox crash", Evidence{Conditions: []string{"SandboxFailed"}, Logs: []string{"panic: runtime error"}}, false, FailureProduct},
		{"no evidence", Evidence{}, false, FailureProduct},

		// Tool output from the investigated cluster is not provider evidence.
		{"kubernetes rbac", logs(`Error from server (Forbidden): pods is forbidden: User "system:serviceaccount:x:y" cannot list resource "pods"`, "permission denied while reading /tmp/x"), false, FailureProduct},
		{"kubernetes not found", logs(`Error from server (NotFound): pods "order-fulfillment-daemon" not found`), false, FailureProduct},
		{"kubernetes configmap named model", logs(`Error from server (NotFound): configmaps "model-config" not found`), false, FailureProduct},
		{"other service permission denied", logs("oc logs checkout: PERMISSION_DENIED", "panic: runtime error"), false, FailureProduct},
		{"curl 403 from alertmanager", logs(`curl -i http://alertmanager:9093 -> "HTTP/1.1 403 Forbidden"`), false, FailureProduct},
		{"model mention then tool output", logs(`[agent] Starting query (model=claude-haiku-5-5) tool oc: Error from server (NotFound): pods "x" not found`), false, FailureProduct},
		{"otel body on one line", logs(`{"body": "model=gpt-6-luna\ncalled oc get deploy: deployments.apps \"order\" not found"}`), false, FailureProduct},
		{"model mention then deprecated api", logs(`model=gemini-3.1-flash-lite; warning: the v1beta1 API is deprecated`), false, FailureProduct},
		{"stray status number", logs("processed 401 log lines; 403 events"), false, FailureProduct},
		{"application exception in tool output", logs("KeyError: invalid api key"), false, FailureProduct},
		{"anthropic sdk exception in logs", logs("anthropic.AuthenticationError: {'type': 'authentication_error', 'message': 'invalid x-api-key'}"), false, FailureCredentials},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.evidence, tc.timedOut); got != tc.want {
				t.Fatalf("Classify() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSwappedRows(t *testing.T) {
	last := &LastRun{Date: "2026-05-01", Route: "openai", Result: "passed"}
	history := []Record{
		{Slot: "routes.openai.extras", Model: "old", ReplacedBy: "new", SwappedAt: "2026-05-02", ExpiresAt: "2026-11-02", LastRun: last},
		{Slot: "routes.gemini.primary", Model: "expired", SwappedAt: "2026-01-01", ExpiresAt: "2026-07-01"},
		{Slot: "routes.claude.primary", Model: "expires-today", SwappedAt: "2026-05-01", ExpiresAt: "2026-11-01"},
	}
	got := SwappedRows(history, "2026-11-01")
	want := []SwappedRow{{Slot: "routes.openai.extras", Route: "openai", Model: "old", ReplacedBy: "new", SwappedAt: "2026-05-02", ExpiresAt: "2026-11-02", LastRun: last}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SwappedRows() = %+v, want %+v", got, want)
	}
}

func testSummary() Summary {
	return Summary{
		GeneratedAt:    "2026-12-01T03:00:00Z",
		OperatorCommit: "abc123",
		ModelVersions:  "routes:\n  openai: {family: openai, primary: a}\n",
		Results: []Run{
			{Date: "2026-12-01", Route: "openai", Model: "a", Result: ResultPassed, DurationSeconds: 95},
			{Date: "2026-12-01", Route: "azure-openai", Model: "b|c", Result: ResultFailed, FailureClass: FailureProduct, DurationSeconds: 4, Reason: "Error code: 400\nreasoning_effort"},
		},
		Swapped: []SwappedRow{
			{Slot: "routes.openai.extras", Route: "openai", Model: "old", ReplacedBy: "a", SwappedAt: "2026-11-01", ExpiresAt: "2027-05-01", LastRun: &LastRun{Date: "2026-10-31", Route: "openai", Result: ResultFailed}},
			{Slot: "routes.gemini.primary", Route: "gemini", Model: "older", SwappedAt: "2026-10-01", ExpiresAt: "2027-04-01"},
		},
	}
}

func TestSummaryJSON(t *testing.T) {
	data, err := json.Marshal(testSummary())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"generatedAt", "operatorCommit", "modelVersions", "results", "swapped"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("summary JSON lacks %q: %s", key, data)
		}
	}
	failed := doc["results"].([]any)[1].(map[string]any)
	for key, want := range map[string]any{"date": "2026-12-01", "route": "azure-openai", "model": "b|c", "result": "failed", "failureClass": "product", "durationSeconds": float64(4)} {
		if failed[key] != want {
			t.Errorf("results[1].%s = %v, want %v", key, failed[key], want)
		}
	}
	locked := doc["swapped"].([]any)[0].(map[string]any)["lastRun"].(map[string]any)
	if locked["date"] != "2026-10-31" || locked["result"] != "failed" {
		t.Errorf("swapped lastRun: %v", locked)
	}
}

// The swap helper must read the smoke job's summary and never take a locked
// row as the last run of a model.
func TestSwapReadsSmokeSummary(t *testing.T) {
	summary := testSummary()
	data, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var parsed Summary
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	versions := []byte("routes:\n  openai: {family: openai, primary: a, extras: [old2]}\n")
	_, history, _, err := Swap(versions, []byte("[]"), "routes.openai.primary", "a", "a2", "2026-12-02", parsed)
	if err != nil {
		t.Fatal(err)
	}
	records, err := ParseHistory(history)
	if err != nil || len(records) != 1 || records[0].LastRun == nil || records[0].LastRun.Result != ResultPassed {
		t.Fatalf("history from smoke summary: %+v, %v", records, err)
	}
	_, history, warnings, err := Swap(versions, []byte("[]"), "routes.openai.extras", "old2", "x", "2026-12-02", Summary{Swapped: []SwappedRow{{Route: "openai", Model: "old2", LastRun: &LastRun{Date: "2026-11-01", Route: "openai", Result: ResultPassed}}}})
	if err != nil || len(warnings) != 1 || strings.Contains(string(history), "2026-11-01") {
		t.Fatalf("locked row used as last run: %s, %v, %v", history, warnings, err)
	}
}

func TestSummaryMarkdown(t *testing.T) {
	md := testSummary().Markdown()
	for _, want := range []string{
		"- Operator commit: abc123",
		"- Results: 1 passed, 1 failed",
		"| Route | Model | Result | Failure class | Duration | Date | Notes |",
		"| openai | a | passed | - | 1m35s | 2026-12-01 | - |",
		`| azure-openai | b\|c | failed | product | 0m04s | 2026-12-01 | Error code: 400 reasoning_effort |`,
		"| openai | old | locked (last run failed) | - | - | 2026-10-31 | swapped 2026-11-01 for a, expires 2027-05-01 |",
		"| gemini | older | locked (no run recorded) | - | - | - | swapped 2026-10-01, expires 2027-04-01 |",
		"```yaml\nroutes:\n  openai: {family: openai, primary: a}\n```",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if strings.Count(md, "| Route |") != 1 {
		t.Errorf("want one table:\n%s", md)
	}
	if strings.Contains(md, "Partial run") {
		t.Errorf("full run marked partial:\n%s", md)
	}
	partial := testSummary()
	partial.RouteFilter = []string{"openai"}
	if md := partial.Markdown(); !strings.Contains(md, "- **Partial run:** limited to routes openai (E2E_SMOKE_ROUTES)") {
		t.Errorf("partial run not marked:\n%s", md)
	}
}
