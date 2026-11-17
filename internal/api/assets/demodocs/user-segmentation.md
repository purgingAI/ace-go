# User Segmentation — Sample Technical Doc

> Generic sample document bundled for the ACE demo.

## 1. Overview
Builds user segments ("salaried users who sent money abroad in the last 30 days") from rules over flattened user and transaction tables.

## 2. Pipeline
`OLTP databases → CDC (Debezium) → Kafka → flattened analytics tables (ClickHouse) → rule evaluator → segment membership`

## 3. Rule model
A segment is a tree of conditions: `field  operator  value`, combined with AND / OR.
Example: `country = 'AE' AND txn_count_30d >= 3 AND kyc_level = 'FULL'`.

## 4. Refresh modes
- **Static** — computed once and frozen
- **Dynamic** — re-evaluated on a schedule, with membership diffs emitted as events

## 5. Consumers
The incentive engine (targeting) and the notification engine (audiences) read segment membership by id.

## 6. Troubleshooting
- *Empty segment* → check CDC lag and that the flattened table has the field populated.
- *Wrong values for an encrypted field* → the decryption key differs per environment.
