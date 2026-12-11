package agenticrun

import (
	"encoding/json"
	"strconv"
	"strings"

	agenticv1alpha1 "github.com/openshift/lightspeed-agentic-operator/api/v1alpha1"
)

var schemaReplacer = strings.NewReplacer(
	"{{maxLenDiagnosisSummary}}", strconv.Itoa(maxLenDiagnosisSummary),
	"{{maxLenDiagnosisRootCause}}", strconv.Itoa(maxLenDiagnosisRootCause),
	"{{maxLenOptionTitle}}", strconv.Itoa(maxLenOptionTitle),
	"{{maxLenOptionSummary}}", strconv.Itoa(maxLenOptionSummary),
	"{{maxLenPlanDescription}}", strconv.Itoa(maxLenPlanDescription),
	"{{maxLenActionCommand}}", strconv.Itoa(maxLenActionCommand),
	"{{maxLenActionType}}", strconv.Itoa(maxLenActionType),
	"{{maxLenActionDescription}}", strconv.Itoa(maxLenActionDescription),
	"{{maxLenRollbackDescription}}", strconv.Itoa(maxLenRollbackDescription),
	"{{maxLenRollbackCommand}}", strconv.Itoa(maxLenRollbackCommand),
	"{{maxLenVerificationDescription}}", strconv.Itoa(maxLenVerificationDescription),
	"{{maxLenVerificationStepName}}", strconv.Itoa(maxLenVerificationStepName),
	"{{maxLenVerificationStepCommand}}", strconv.Itoa(maxLenVerificationStepCommand),
	"{{maxLenVerificationStepExpected}}", strconv.Itoa(maxLenVerificationStepExpected),
	"{{maxLenVerificationStepType}}", strconv.Itoa(maxLenVerificationStepType),
	"{{maxLenRBACJustification}}", strconv.Itoa(maxLenRBACJustification),
)

// Default JSON Schemas sent to the agent for LLM structured output enforcement.
// Each phase has a known response shape. For analysis, spec.analysisOutput
// controls the base schema (Default or Minimal mode) and optionally injects
// a custom schema as a required "components" property in each option.
//
// Portable string constraints: never combine pattern/format with
// minLength/maxLength on one field. xgrammar drops the length
// (mlc-ai/xgrammar#966) and some vLLM versions reject the request with HTTP 400.
// Encode the length in the pattern instead, and state it in the description
// (rbac namespace: DNS-1123 label, 1 + {0,61} + 1 = at most 63 characters).

var AnalysisOutputSchema = json.RawMessage(schemaReplacer.Replace(`{
  "type": "object",
  "properties": {
    "actionRequired": {
      "type": "string",
      "enum": ["True", "False"],
      "description": "Whether remediation action is required. Set to 'False' when the issue is a false alarm, already self-healed, or no cluster changes are needed. When 'False', provide a diagnosis explaining why no action is needed and omit options."
    },
    "diagnosis": {
      "type": "object",
      "description": "Top-level root cause analysis. Required when actionRequired is false. When actionRequired is true, diagnosis is provided per-option instead.",
      "properties": {
        "summary": { "type": "string", "maxLength": {{maxLenDiagnosisSummary}}, "description": "Markdown-formatted diagnosis summary explaining the problem, symptoms, and findings" },
        "rootCause": { "type": "string", "maxLength": {{maxLenDiagnosisRootCause}}, "description": "Keep the root cause concise: explain the causal chain, including affected services when relevant, in a few sentences. Put detailed findings in the diagnosis summary" }
      },
      "required": ["summary", "rootCause"]
    },
    "options": {
      "type": "array",
      "description": "One or more remediation options, ordered by recommendation. Required when actionRequired is true. Provide an empty array [] when actionRequired is false.",
      "minItems": 0,
      "items": {
        "type": "object",
        "properties": {
          "title": { "type": "string", "maxLength": {{maxLenOptionTitle}}, "description": "Short human-readable title for this option (e.g., 'Increase memory limit', 'Scale horizontally')" },
          "summary": { "type": "string", "maxLength": {{maxLenOptionSummary}}, "description": "Brief one-paragraph summary of this remediation approach" },
          "diagnosis": {
            "type": "object",
            "properties": {
              "summary": { "type": "string", "maxLength": {{maxLenDiagnosisSummary}}, "description": "Markdown-formatted root cause analysis explaining the problem, symptoms, and findings" },
              "rootCause": { "type": "string", "maxLength": {{maxLenDiagnosisRootCause}}, "description": "Keep the root cause concise: explain the causal chain, including affected services when relevant, in a few sentences. Put detailed findings in the diagnosis summary" }
            },
            "required": ["summary", "rootCause"]
          },
          "remediationPlan": {
            "type": "object",
            "properties": {
              "description": { "type": "string", "maxLength": {{maxLenPlanDescription}}, "description": "Markdown-formatted summary of the overall remediation approach" },
              "actions": {
                "type": "array",
                "description": "Ordered list of exact remediation actions. Each action is one kubectl/oc command or MCP tool call.",
                "items": {
                  "type": "object",
                  "properties": {
                    "command": { "type": "string", "maxLength": {{maxLenActionCommand}}, "description": "Exact executable kubectl/oc command or MCP tool name with JSON arguments (e.g., 'update_deployment_image({\"namespace\":\"production\"})')" },
                    "type": { "type": "string", "maxLength": {{maxLenActionType}}, "description": "Action phase category (e.g., 'pre-check', 'mutation', 'wait', 'post-check')" },
                    "description": { "type": "string", "maxLength": {{maxLenActionDescription}}, "description": "What this action does and why" }
                  },
                  "required": ["command", "type", "description"]
                }
              },
              "reversible": { "type": "string", "enum": ["Reversible", "Irreversible", "Partial"], "description": "Whether this remediation can be rolled back. Reversible: fully undoable. Irreversible: cannot undo. Partial: some actions undoable" },
              "rollbackPlan": {
                "type": "object",
                "description": "How to undo the remediation if it fails or causes issues. Required when reversible is Reversible or Partial.",
                "properties": {
                  "description": { "type": "string", "maxLength": {{maxLenRollbackDescription}}, "description": "How to undo the remediation if it fails or causes issues" },
                  "command": { "type": "string", "maxLength": {{maxLenRollbackCommand}}, "description": "The rollback command or steps to execute" }
                },
                "required": ["description", "command"]
              }
            },
            "required": ["description", "actions", "reversible"]
          },
          "verification": {
            "type": "object",
            "properties": {
              "description": { "type": "string", "maxLength": {{maxLenVerificationDescription}}, "description": "Summary of how to verify the remediation worked" },
              "steps": {
                "type": "array",
                "description": "Ordered verification checks for the verification agent to run after execution",
                "items": {
                  "type": "object",
                  "properties": {
                    "name": { "type": "string", "maxLength": {{maxLenVerificationStepName}}, "description": "Short check identifier (e.g., 'pod-running', 'memory-usage-normal')" },
                    "command": { "type": "string", "maxLength": {{maxLenVerificationStepCommand}}, "description": "Command or API call to run (e.g., 'oc get pod -n production -l app=web -o jsonpath={.status.phase}')" },
                    "expected": { "type": "string", "maxLength": {{maxLenVerificationStepExpected}}, "description": "Expected output or condition (e.g., 'Running', 'ready=true')" },
                    "type": { "type": "string", "maxLength": {{maxLenVerificationStepType}}, "description": "Check category (e.g., 'command', 'metric', 'condition')" }
                  },
                  "required": ["name", "type"]
                }
              }
            },
            "required": ["description"]
          },
          "rbac": {
            "type": "object",
            "properties": {
              "namespaceScoped": {
                "type": "array",
                "description": "RBAC rules scoped to their declared namespaces",
                "items": {
                  "type": "object",
                  "properties": {
                    "namespace": { "type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", "description": "Target namespace for this rule. Must be a valid Kubernetes namespace name (lowercase alphanumeric and hyphens, at most 63 characters, no wildcards)." },
                    "apiGroups": { "type": "array", "items": { "type": "string" }, "minItems": 1, "description": "API groups (e.g., '', 'apps', 'batch'). Use empty string '' for the core API group (pods, services, configmaps, etc.). Non-empty — if you cannot name the API group, omit the entire rule" },
                    "resources": { "type": "array", "items": { "type": "string", "minLength": 1 }, "minItems": 1, "description": "Resource types (e.g., 'pods', 'deployments', 'configmaps'). Non-empty — if you cannot name specific resources, omit the entire rule" },
                    "resourceNames": { "type": "array", "items": { "type": "string" }, "description": "Restrict to specific named resources. Omit to allow all resources of the given type" },
                    "verbs": { "type": "array", "items": { "type": "string", "minLength": 1 }, "minItems": 1, "description": "Allowed operations (e.g., 'get', 'list', 'patch', 'delete'). Non-empty — if you cannot name specific verbs, omit the entire rule" },
                    "justification": { "type": "string", "minLength": 1, "maxLength": {{maxLenRBACJustification}}, "description": "Why this permission is needed (e.g., 'Need to patch deployment to increase memory limit')" }
                  },
                  "required": ["namespace", "apiGroups", "resources", "verbs", "justification"]
                }
              },
              "clusterScoped": {
                "type": "array",
                "description": "RBAC rules for cluster-wide or non-namespaced resources (e.g., nodes, CRDs)",
                "items": {
                  "type": "object",
                  "properties": {
                    "apiGroups": { "type": "array", "items": { "type": "string" }, "minItems": 1, "description": "API groups (e.g., '', 'apps', 'batch'). Use empty string '' for the core API group (pods, services, configmaps, etc.). Non-empty — if you cannot name the API group, omit the entire rule" },
                    "resources": { "type": "array", "items": { "type": "string", "minLength": 1 }, "minItems": 1, "description": "Resource types (e.g., 'nodes', 'clusterroles'). Non-empty — if you cannot name specific resources, omit the entire rule" },
                    "resourceNames": { "type": "array", "items": { "type": "string" }, "description": "Restrict to specific named resources. Omit to allow all resources of the given type" },
                    "verbs": { "type": "array", "items": { "type": "string", "minLength": 1 }, "minItems": 1, "description": "Allowed operations (e.g., 'get', 'list', 'patch', 'delete'). Non-empty — if you cannot name specific verbs, omit the entire rule" },
                    "justification": { "type": "string", "minLength": 1, "maxLength": {{maxLenRBACJustification}}, "description": "Why this permission is needed" }
                  },
                  "required": ["apiGroups", "resources", "verbs", "justification"]
                }
              }
            }
          }
        },
        "required": ["title", "diagnosis", "remediationPlan", "verification"]
      }
    }
  },
  "required": ["actionRequired", "options"]
}`))

// MinimalAnalysisOutputSchema is the base analysis output schema used
// when AnalysisOutputMode is Minimal. It contains only the options array
// with title per option. Built-in properties (diagnosis, remediationPlan, rbac,
// verification, summary) are omitted. If execution or verification steps
// exist, those specific property definitions are added back dynamically.
var MinimalAnalysisOutputSchema = json.RawMessage(schemaReplacer.Replace(`{
  "type": "object",
  "properties": {
    "actionRequired": {
      "type": "string",
      "enum": ["True", "False"],
      "description": "Whether remediation action is required. Set to 'False' when the issue is a false alarm, already self-healed, or no cluster changes are needed."
    },
    "diagnosis": {
      "type": "object",
      "description": "Top-level root cause analysis. Required when actionRequired is false.",
      "properties": {
        "summary": { "type": "string", "maxLength": {{maxLenDiagnosisSummary}}, "description": "Markdown-formatted diagnosis summary" },
        "rootCause": { "type": "string", "maxLength": {{maxLenDiagnosisRootCause}}, "description": "Keep the root cause concise: explain the causal chain, including affected services when relevant, in a few sentences. Put detailed findings in the diagnosis summary" }
      },
      "required": ["summary", "rootCause"]
    },
    "options": {
      "type": "array",
      "description": "One or more output options, ordered by recommendation. Required when actionRequired is true.",
      "minItems": 0,
      "items": {
        "type": "object",
        "properties": {
          "title": { "type": "string", "maxLength": {{maxLenOptionTitle}}, "description": "Short human-readable title for this option" }
        },
        "required": ["title"]
      }
    }
  },
  "required": ["actionRequired", "options"]
}`))

var ExecutionOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "success": { "type": "boolean", "description": "Whether all execution actions completed successfully" },
    "actionsTaken": {
      "type": "array",
      "description": "List of actions actually performed, in order",
      "items": {
        "type": "object",
        "properties": {
          "type": { "type": "string", "description": "Action category (e.g., 'patch', 'scale', 'restart')" },
          "description": { "type": "string", "description": "What was done (e.g., 'Patched deployment/web to set memory limit to 512Mi')" },
          "outcome": { "type": "string", "enum": ["Succeeded", "Failed"], "description": "Whether this individual action succeeded or failed" },
          "output": { "type": "string", "description": "Command output or API response from the action" },
          "error": { "type": "string", "description": "Error message if the action failed" }
        },
        "required": ["type", "description", "outcome"]
      }
    }
  },
  "required": ["success", "actionsTaken"]
}`)

var VerificationOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "success": { "type": "boolean", "description": "Whether all verification checks passed" },
    "checks": {
      "type": "array",
      "description": "Individual verification check results",
      "items": {
        "type": "object",
        "properties": {
          "name": { "type": "string", "maxLength": 253, "description": "Check identifier matching the analysis verification plan (e.g., 'pod-running')" },
          "source": { "type": "string", "maxLength": 4096, "description": "The command or query that was run (e.g., 'oc get pod -n production -o jsonpath={.status.phase}', 'promql: rate(container_cpu_usage_seconds_total[5m])')" },
          "value": { "type": "string", "maxLength": 4096, "description": "Actual observed value (e.g., 'Running', '3 replicas')" },
          "result": { "type": "string", "enum": ["Passed", "Failed"], "description": "Whether the observed value matches expectations" }
        },
        "required": ["name", "result", "source", "value"]
      }
    },
    "summary": { "type": "string", "description": "Overall verification summary in Markdown" }
  },
  "required": ["success", "checks", "summary"]
}`)

var EscalationOutputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "success": { "type": "boolean", "description": "Whether the escalation analysis completed successfully" },
    "summary": { "type": "string", "description": "Markdown summary of the escalation analysis and recommendations" },
    "content": { "type": "string", "description": "Detailed escalation content: root cause analysis across all failed attempts, recommended next steps, and any information for the escalation target" }
  },
  "required": ["success", "summary", "content"]
}`)

var defaultOutputSchemas = map[string]json.RawMessage{
	"analysis":     AnalysisOutputSchema,
	"execution":    ExecutionOutputSchema,
	"verification": VerificationOutputSchema,
	"escalation":   EscalationOutputSchema,
}

// builtInPropertyJSON holds pre-serialized property definitions from
// AnalysisOutputSchema. Stored as raw JSON to avoid shared map aliasing
// when injected into Minimal mode schemas.
var builtInPropertyJSON map[string]json.RawMessage

func init() {
	var schema map[string]any
	_ = json.Unmarshal(AnalysisOutputSchema, &schema)
	options := schema["properties"].(map[string]any)["options"].(map[string]any)
	items := options["items"].(map[string]any)
	allProps := items["properties"].(map[string]any)

	builtInPropertyJSON = make(map[string]json.RawMessage, len(allProps))
	for k, v := range allProps {
		b, _ := json.Marshal(v)
		builtInPropertyJSON[k] = b
	}
}

func injectBuiltInProperty(props map[string]any, name string) {
	var v any
	_ = json.Unmarshal(builtInPropertyJSON[name], &v)
	props[name] = v
}

func outputSchemaForStep(stepName string, run *agenticv1alpha1.AgenticRun) json.RawMessage {
	if stepName != "analysis" {
		return defaultOutputSchemas[stepName]
	}

	mode := run.Spec.AnalysisOutput.Mode
	if mode == "" {
		mode = agenticv1alpha1.AnalysisOutputModeDefault
	}
	customSchema := run.Spec.AnalysisOutput.Schema

	var baseSchema json.RawMessage
	if mode == agenticv1alpha1.AnalysisOutputModeMinimal {
		baseSchema = MinimalAnalysisOutputSchema
	} else {
		baseSchema = AnalysisOutputSchema
	}

	var schema map[string]any
	_ = json.Unmarshal(baseSchema, &schema)
	options := schema["properties"].(map[string]any)["options"].(map[string]any)
	items := options["items"].(map[string]any)
	props := items["properties"].(map[string]any)

	required := []any{"title"}
	if mode == agenticv1alpha1.AnalysisOutputModeDefault {
		required = append(required, "diagnosis", "remediationPlan")
	}

	if !run.Spec.Execution.IsZero() {
		if mode == agenticv1alpha1.AnalysisOutputModeMinimal {
			injectBuiltInProperty(props, "remediationPlan")
			injectBuiltInProperty(props, "rbac")
			required = append(required, "remediationPlan")
		}
		required = append(required, "rbac")
	}

	if !run.Spec.Verification.IsZero() {
		if mode == agenticv1alpha1.AnalysisOutputModeMinimal {
			injectBuiltInProperty(props, "verification")
		}
		required = append(required, "verification")
	}

	if customSchema != nil {
		var components any
		if b, err := json.Marshal(customSchema); err == nil {
			_ = json.Unmarshal(b, &components)
			props["components"] = components
			required = append(required, "components")
		}
	}

	items["required"] = required
	result, _ := json.Marshal(schema)
	return result
}
