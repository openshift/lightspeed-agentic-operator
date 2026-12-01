package models

import (
	"regexp"
	"strings"
)

// FailureClass explains why a smoke entry failed.
type FailureClass string

const (
	FailureModelUnavailable FailureClass = "model_unavailable"
	FailureCredentials      FailureClass = "credentials"
	FailureTimeout          FailureClass = "timeout"
	FailureProduct          FailureClass = "product"
)

// Provider error text, matched case-insensitively against condition messages
// and against provider-client lines from logs (see providerLine).
var (
	modelUnavailablePatterns = compile(
		`model[_ ]not[_ ]found`,
		`not_found_error`, // Anthropic 404 for an unknown model
		`deploymentnotfound`,
		`(unknown|invalid) model`,
		`model identifier is invalid`,
		// The key is valid but the account is not entitled to this model.
		`access to the model with the specified model id`, // Bedrock
		"(does|do) not have access to model",              // OpenAI 403
		// "The model `gpt-9` does not exist", "Publisher Model `projects/...` was
		// not found": the phrase must directly follow the model identifier, so
		// tool output that merely shares a line with a model name does not match.
		"model:? *[`'\"]?[\\w./:@-]*[`'\"]? +(does not exist|was not found|not found|has been deprecated|is deprecated|has been retired|is retired|has been decommissioned|is no longer available)",
		`model version has reached the end of its life`,
	)
	credentialPatterns = compile(
		`error code: 40[13]\b`,
		`http/[0-9.]+ 40[13]\b`,
		`status[ _]?code[=: ]+40[13]\b`,
		`\b40[13] (unauthorized|forbidden|unauthenticated|permission)`,
		`authentication_?error`,
		`permission_?denied(error)?\b`,
		`\bunauthenticated\b`,
		`(invalid|incorrect) (api|x-api)[ -]key`,
		`invalid_api_key`,
		`accessdeniedexception`,
		`unrecognizedclientexception`,
		`invalidsignatureexception`,
		`security token included in the request is invalid`,
		`defaultcredentialserror`,
		`invalid_grant`,
	)
)

func compile(patterns ...string) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, len(patterns))
	for i, p := range patterns {
		compiled[i] = regexp.MustCompile(`(?i)` + p)
	}
	return compiled
}

// providerLine marks log lines written by provider clients: httpx request
// lines, the sandbox's provider error_type, provider SDK exception lines such
// as "openai.AuthenticationError: Error code: 401 - ...", OpenAI/Anthropic SDK
// status errors and boto3 client errors. Other log lines can contain tool
// output from the investigated cluster (Kubernetes RBAC or NotFound errors,
// PERMISSION_DENIED from other services, application exceptions such as
// "KeyError: ...") and are not provider evidence.
var providerLine = regexp.MustCompile(`(?im)^.*(HTTP Request: |error_type=\w+|^\s*(openai|anthropic|botocore|boto3|google|httpx|litellm|azure)\.[\w.]*(Error|Exception): |Error code: \d{3}|An error occurred \(\w+\) when calling).*$`)

// Evidence is the input to Classify.
type Evidence struct {
	// Conditions are AgenticRun condition reasons and messages. The sandbox
	// reports provider errors there ("Agent error: Error code: 401 - ...").
	Conditions []string
	// Logs are sandbox logs, termination messages and OTEL records. Only
	// provider-client lines are used.
	Logs []string
}

// Classify assigns a failure class. Provider evidence takes precedence over
// the deadline: a run that keeps receiving 401 responses until it times out
// is a credentials failure.
func Classify(ev Evidence, timedOut bool) FailureClass {
	lines := append([]string{}, ev.Conditions...)
	for _, log := range ev.Logs {
		lines = append(lines, providerLine.FindAllString(log, -1)...)
	}
	text := strings.Join(lines, "\n")
	switch {
	case matchesAny(modelUnavailablePatterns, text):
		return FailureModelUnavailable
	case matchesAny(credentialPatterns, text):
		return FailureCredentials
	case timedOut:
		return FailureTimeout
	default:
		return FailureProduct
	}
}

func matchesAny(patterns []*regexp.Regexp, text string) bool {
	for _, p := range patterns {
		if p.MatchString(text) {
			return true
		}
	}
	return false
}
