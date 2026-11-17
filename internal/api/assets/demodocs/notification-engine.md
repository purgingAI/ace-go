# Notification Engine — Sample Technical Doc

> Generic sample document bundled for the ACE demo.

## 1. Overview
Sends push, SMS, email and in-app messages from templates, to single users or whole segments.

## 2. Architecture
Producers publish events to a queue (Kafka) → the engine resolves the template and audience → channel adapters deliver.

## 3. Key concepts
- **Template** — per channel and language, with `{{placeholders}}`
- **Campaign** — template + segment + schedule (now / later / recurring)
- **Delivery log** — one row per recipient per channel with status `QUEUED | SENT | FAILED`

## 4. Guarantees
- Idempotency key per event, so replays don't double-send
- Rate limiting per channel provider
- Quiet hours respected per user timezone

## 5. Troubleshooting
- *Duplicate notifications* → the consumer dedupe key must include the event id, not only the user id.
- *Segment send stuck* → check the audience export job finished before the fan-out started.
