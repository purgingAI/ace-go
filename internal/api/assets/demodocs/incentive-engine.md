# Incentive Engine — Sample Technical Doc

> Generic sample document bundled for the ACE demo. It describes a fictional wallet's promotions service.

## 1. Overview
The **Incentive Engine** decides, per transaction, whether a promotion applies and how much it is worth.
It sits on the payment path, so evaluation must be fast and side-effect free until the payment commits.

### Key features
- **Instant discount** on the fee or on the amount
- **Promo codes** (generated or custom)
- **Segment targeting**: campaigns target user segments from the segmentation service
- **Budget control**: total budget, per-user cap, per-user redemption limit
- **Reserve → consume → release**: budget is held at quote time and settled when the payment commits
- **Maker–checker approval** with a full audit trail

## 2. Architecture
`Admin console → Incentive API → campaign store (SQL)`; the payment service calls `/quote` then `/apply`.

## 3. Data model
- `campaign` — header: id, code, type, status, start/end, budget
- `campaign_rules` — segment ids, merchant ids, corridor, min/max amount
- `campaign_ledger` — one row per reserve / consume / release movement

## 4. Lifecycle
`DRAFT → PENDING_APPROVAL → APPROVED → LIVE → EXPIRED`. A scheduler moves campaigns on start/end time.

## 5. Evaluation
1. Load live campaigns matching the transaction type.
2. Filter by segment membership, merchant and amount rules.
3. Pick the best eligible benefit; reserve budget atomically.
4. On payment success consume the reserve; on failure or timeout release it.

## 6. Troubleshooting
- *Discount shown but not applied* → check that the quote's `campaignId` is passed to `/apply`.
- *Budget not decreasing* → look for reserve rows stuck without a consume/release.
