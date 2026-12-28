# Patching policy (example)

Replace this file with your own rules. The CVE triage workflow cites it.

| Reported severity | Known to be exploited | Priority | Patch within |
| --- | --- | --- | --- |
| Critical | Yes | P1 | 48 hours |
| Critical | No or unknown | P2 | 7 days |
| High | Yes | P2 | 7 days |
| High | No or unknown | P3 | 30 days |
| Medium or low | Any | P4 | Next maintenance window |

- When severity is missing, do not guess it. Escalate the ticket.
- When exploitation status is missing, treat it as unknown and say so.
- Internet-facing systems move up one priority.
- An exception needs a named owner and an end date.
