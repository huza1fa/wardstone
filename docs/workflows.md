# Workflows

A workflow is your process written down: the ordered steps a kind of ticket goes
through, and who does each one. Specialists think inside a step. Wardstone, not
the model, decides which step comes next.

Workflows connect to the tools you already run. Wardstone does not ship an
integration for your MDM, scanner, or patching product:

- **Facts in:** ticket fields, sent by Jira Automation or anything that can call
  the ticket webhook.
- **Work out:** a task step names who does the work and what is needed.
- **Proof back:** a person marks the task done, or your tool reports it.

A workflow never grants a permission. Specialist allowlists, capability policy,
and SHADOW/REVIEW rules apply to every step, and continuing a step never approves
an infrastructure change.

## Define one

Add a `workflows` list to `WARDSTONE_CONFIG_FILE` and restart. A complete example
with a vendor review and a CVE process is in
[`examples/workflows.yaml`](../examples/workflows.yaml).

`match` uses the same selectors as [routing rules](development.md#jira-ticket-routing-metadata)
(`projects`, `sources`, `issue_types`, `request_types`, `components`, `labels`,
`fields`). The first match owns the ticket. Tickets that match nothing keep the
ordinary routing. Only new tickets start a workflow; existing cases are untouched.

| Step type | What happens | Settings |
| --- | --- | --- |
| `investigate` | A specialist collects evidence and writes a cited report. The first step must be this type. | `specialist` (required), `instructions`, `inputs`, `no_questions` |
| `approval` | Waits for an operator to continue or stop. | `instructions` (required) |
| `task` | Waits for work outside Wardstone to be reported. | `assignee`, `instructions` (required), `due` |
| `notify` | Drafts a fixed message to the requester. In REVIEW it is sent only after the normal message review; SHADOW never sends. | `message` (required) |

Every step has a unique `id` and an optional `title`. `inputs` fill in ticket
fields for one step, such as which runbook to read. `no_questions` suits tickets
opened by a scanner, where nobody can answer. A workflow has at most 20 steps.

`group_by: CVE` joins a new ticket to the run already open for the same single
value of that ticket field. The joined ticket closes with a pointer to the first
one and uses no model call. Tickets with no value, or several, get their own run.

A run keeps the definition it started with. Editing the file changes new runs only.

## Follow the work

The console's **Workflows** section lists each run with its steps. The badge
counts runs waiting for your decision. Each finished step says who vouches for it:

- **Wardstone:** it did the step itself.
- **A person:** a named operator decided, or reported the work done.
- **A tool:** your software reported it. Wardstone did not check the result.

When a step does not end normally, the run stops and asks you:

| What happened | What to do |
| --- | --- |
| A report escalates, or a task is reported as failed | Read it, then **Continue** or **Stop workflow** with a reason. If the next step is already an approval, an escalated report goes straight to it. |
| An investigation fails | Open the case and retry it. The run continues with the new attempt. |
| A task passes its due date | It is marked overdue. Nothing is sent and nothing advances by itself. |
| The work is no longer needed | **Cancel this workflow** ends the run and its active investigation. |

Task instructions appear only in Wardstone. They are not posted to Jira or sent
to the assignee yet.

## Report a task from your own tool

Set `WARDSTONE_WORKFLOW_CALLBACK_TOKEN` to a strong secret that is used for
nothing else. It can only report on active tasks. It cannot approve a step, read
a case, or start a workflow. Without the setting, the endpoint is off.

```sh
curl -X POST "$WARDSTONE_API_URL/v1/workflows/tasks" \
  -H "Authorization: Bearer $WARDSTONE_WORKFLOW_CALLBACK_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"request_id":"patch-SEC-42-001","tool":"patch-job","ticket":"SEC-42",
       "step":"patch","outcome":"done","note":"12 of 12 devices updated"}'
```

`outcome` is `done` or `failed`. Repeating a report with the same `request_id` and
content is safe; changing the content under the same ID returns 409.

## Operator API

These use the operator token. Commands need `request_id`, `actor`, and `reason`,
as described in the [operator guide](operator-guide.md#operator-api).

| Method | Route | Adds |
| --- | --- | --- |
| GET | `/v1/admin/workflows` | |
| POST | `/v1/admin/workflows/runs/{id}/steps/{step}/decision` | `decision`: `continue` or `stop` |
| POST | `/v1/admin/workflows/runs/{id}/steps/{step}/complete` | `outcome`: `done` or `failed` |
| POST | `/v1/admin/workflows/runs/{id}/cancel` | |
