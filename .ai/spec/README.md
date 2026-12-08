# Lightspeed Agentic Operator -- Specifications

Behavioral rules, architecture specs, and implementation guides for the lightspeed-agentic-operator -- a Kubernetes operator that drives AI-assisted `AgenticRun` workflows through analysis, execution, and verification phases with human approval gates.

## Structure

| Layer | Path | Purpose |
|---|---|---|
| **what/** | `.ai/spec/what/` | Behavioral rules. What the system must do. Implementation-agnostic. |
| **how/** | `.ai/spec/how/` | Codebase navigation. How the code is organized. Implementation-specific. |

## Scope

These specs cover the **lightspeed-agentic-operator** Go/kubebuilder application only. The sandbox runtime, console plugin frontend, and skills packaging are separate projects with their own specs.

## Audience

AI agents. Content is optimized for precision and machine consumption.

## Quick Start

| Task | Start here |
|---|---|
| Understand the system | `what/system-overview.md` |
| Understand the run workflow | `what/run-lifecycle.md` |
| Look up a CRD field | `what/crd-api.md` |
| Understand the approval system | `what/approval.md` |
| Understand sandbox pod lifecycle | `what/sandbox-execution.md` |
| Understand Agentic Watsonx CRD and handoff [PLANNED: OLS-3052] | `what/crd-api.md` rules 20b/21c; `what/sandbox-execution.md` rules 16–16b; parent `ols/.ai/spec/what/agentic-watsonx-provider.md` |
| Understand product e2e testing | `what/product-e2e-testing.md` |
| Run disconnected Gemma product e2e | `how/disconnected-product-e2e.md` |
| Understand the model compatibility smoke job and model-versions file | `what/product-e2e-testing.md` (Model compatibility smoke) |
| Understand Agentic data collection traces | `what/data-collection.md` |
| Navigate the project layout | `how/project-structure.md` |
| Understand the kill switch / system config | `what/system-config.md` |
| Navigate the controller codebase | `how/reconciler.md` |
| Understand the CLI plugin | `how/cli.md` |
| Read persisted CLI run details [OLS-4238] | `what/cli-run-details.md` |
| Self-review before pushing a PR | `operator-self-review-checklist.md` |

## Cross-Reference

| what/ | how/ |
|---|---|
| `what/system-overview.md` | `how/project-structure.md` |
| `what/run-lifecycle.md` | `how/reconciler.md` |
| `what/crd-api.md` | `how/reconciler.md`, `how/cli.md` |
| `what/approval.md` | `how/reconciler.md`, `how/cli.md` |
| `what/sandbox-execution.md` | `how/reconciler.md` |
| `what/data-collection.md` | Operator lifecycle trace production and batch sandbox propagation; shared semantics are authoritative in `ols/.ai/spec/what/agentic-data-collection.md` |

## Conventions

- **Rule numbering:** behavioral rules are numbered sequentially within each what/ file.
- **Planned changes:** unimplemented behavior is marked with `[PLANNED]` or `[PLANNED: OLS-XXXX]` inline next to the rule it affects.
- **Constraints:** component-specific and cross-cutting constraints go in the relevant what/ file's Constraints section, co-located with behavioral rules.
- **Authority:** what/ specs are authoritative for behavior. how/ specs are authoritative for implementation. When they conflict, what/ wins.
- **When to create a new file vs. extend an existing one:** if the new concern has its own lifecycle, configuration surface, and can be understood independently, it gets its own file. If it's a capability added to an existing component, it goes in that component's file.
- CRD field names reference `spec.*` and `status.*` paths.
- Internal constants are stated as behavioral rules without numeric values.

## Project Context

This operator watches `AgenticRun` CRs and drives them through a multi-phase workflow (analysis, execution, verification) with human approval gates. It executes each agent step as a batch sandbox: the operator writes an input ConfigMap, creates a Pod or SandboxClaim, and observes the Result CR created by the sandbox. The console plugin provides the human-facing UI. Skills are mounted as OCI image volumes.

Jira tracking: Feature OCPSTRAT-3095, Epic OLS-2894, Kill Switch OLS-3018.
