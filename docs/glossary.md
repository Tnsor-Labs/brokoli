# Glossary

This glossary explains common observability terms for readers evaluating or operating brokoli as a self-hosted monitoring tool.

## Terms

**Alert**
A notification sent when a condition needs attention, such as a failed check or a metric crossing a threshold.

**Check**
A test run against a service or endpoint to confirm that it responds as expected.

**Dashboard**
A view that brings related metrics, checks and status information together for quick review.

**Incident**
A period where a service is unavailable or degraded and needs investigation or repair.

**Ingestion**
Receiving telemetry data from services, agents or integrations so it can be stored and queried.

**Log**
A timestamped record of an event. Logs help explain what happened, but they should not contain secrets or unnecessary personal data.

**Metric**
A numeric measurement over time, such as response time, error count or resource use.

**Monitor**
A configured check or rule that watches a service and reports its status.

**Observability**
The ability to understand a system from its outputs, including metrics, logs, traces and health checks.

**Retention**
How long monitoring data is kept before it is deleted or summarised. Retention affects storage use and historical reporting.

**Self-hosting**
Running brokoli on infrastructure controlled by the user or organisation.

**Telemetry**
Data emitted by a system about its behaviour and health.

**Threshold**
A limit that triggers a status change or alert when a value crosses it.

**Trace**
A record of a request as it moves through services, useful for finding where time was spent or where an error began.

**Uptime**
The proportion of time a service is available during a measured period.

## Operating notes

Name monitors after the user visible service they protect, set thresholds from normal behaviour, and review retention before storage grows unexpectedly.
