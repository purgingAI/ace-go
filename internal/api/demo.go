package api

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Demo mode: a self-contained console for showing User Segmentation, the
// Notification Engine and the Incentive Engine to an audience.
//
// Deliberately separate from the main ACE page: a demo should not be able to
// destabilise the console, and the graph here is CURATED rather than derived.
// The general constellation draws whatever the knowledge graph holds, which is
// honest but unreadable at a glance; for three features the useful picture is
// a hand-authored one whose every node and edge is labelled and sourced from
// the technical documentation embedded below.

//go:embed assets/demo.html
var demoHTML []byte

//go:embed assets/demodocs/*.md
var demoDocs embed.FS

//go:embed assets/demo.js
var demoJS []byte

func (s *Server) demoAsset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Write(demoJS)
}

func (s *Server) demoUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(demoHTML)
}

type demoNode struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Group   string `json:"group"` // seg | notif | incent | shared
	Kind    string `json:"kind"`  // hub | service | store | external | table
	Detail  string `json:"detail"`
	Hub     bool   `json:"hub,omitempty"`
}

type demoEdge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Label  string `json:"label"`
	Detail string `json:"detail"`
	Cross  bool   `json:"cross,omitempty"` // between two feature hubs — drawn prominently
}

// demoGraph is the curated map of the three features. Every entry is taken
// from the "Integration Points" sections of the embedded docs, so what is on
// screen matches what the agent will say about it.
func demoGraph() map[string]any {
	nodes := []demoNode{
		// ---- User Segmentation ----
		{"seg", "User Segmentation", "seg", "hub", "Defines audiences as rules over ClickHouse. Answers both 'who is in this segment' (batch) and 'is this one user in it' (per transaction, in milliseconds).", true},
		{"seg.rules", "Rule Engine", "seg", "service", "Turns a segment definition into SQL. Supports STATIC (frozen membership) and DYNAMIC (re-evaluated on every read) segments.", false},
		{"seg.flat", "seg_*_flat tables", "seg", "table", "Four denormalised ClickHouse tables (ReplacingMergeTree). The only source segmentation reads — there is no fallback to the operational databases.", false},
		{"seg.contains", "audienceContains", "seg", "service", "SELECT 1 FROM (<segment query>) WHERE id = ? LIMIT 1 — wraps the segment SQL and filters to one id rather than materialising the whole audience.", false},
		{"seg.refs", "getUserRefsByIds", "seg", "service", "Returns (id, full_name, identifier, entity_type) so ledgers can show a wallet id for customers and a MID for merchants.", false},

		// ---- Notification Engine ----
		{"notif", "Notification Engine", "notif", "hub", "Delivers campaign and transactional messages across app push, SMS and email, with templates and scheduling.", true},
		{"notif.exec", "Campaign Execution", "notif", "service", "collectDistinctUserIds(segmentIds) resolves recipients AT EXECUTION TIME, then fetchUserBatch hydrates mobile, email and FCM token.", false},
		{"notif.tpl", "Templates & Variables", "notif", "service", "Template bodies with variable resolution, so one campaign personalises per recipient.", false},
		{"notif.sched", "Scheduling", "notif", "service", "Campaign lifecycle and scheduled sends. A campaign approved days earlier resolves its audience only when it actually fires.", false},
		{"notif.fcm", "Firebase FCM", "notif", "external", "FCMInitializerImpl starts the Firebase Admin SDK at boot; FCMServiceImpl sends the push.", false},

		// ---- Incentive Engine ----
		{"incent", "Incentive Engine", "incent", "hub", "Decides whether a transaction earns a benefit, computes it, and holds budget against it. Two benefit types are live; cashback and FX promotion are 'coming soon'.", true},
		{"incent.eval", "Evaluation Engine", "incent", "service", "/evaluate and /evaluate/apply run during pricing. Best-effort by design: an incentive failure must never fail the payment.", false},
		{"incent.budget", "Budget Reserve", "incent", "service", "Reserve → consume → release. /reserve/release is called when a checkout is abandoned so budget is not stranded.", false},
		{"incent.benefit", "Benefit Computation", "incent", "service", "Computes the benefit per type — instant discount and fee discount today.", false},
		{"incent.s3", "S3 (approvals)", "incent", "external", "Approval documents uploaded via multipart and served back as signed URLs.", false},

		// ---- Shared substrate ----
		{"shared.campaign", "campaign table + CampaignStatus", "shared", "store", "SHARED ENTITY. Notification and Incentive both use it, so a campaign's approval state is one thing, not two.", false},
		{"shared.ch", "ClickHouse", "shared", "store", "Holds the seg_*_flat tables that all three features ultimately read from.", false},
		{"shared.cdc", "CDC Pipeline", "shared", "service", "Debezium → Kafka → ClickHouse. The exclusive writer of seg_*_flat; everything downstream assumes it is current to within seconds.", false},
		{"shared.txn", "Transaction Service", "shared", "external", "Calls the Incentive Engine during pricing and on abandonment.", false},
		{"shared.approve", "CampaignApprovalNotifier", "shared", "service", "Sits on the incentive side but sends its approval-stage notices through the Notification Engine.", false},
	}

	edges := []demoEdge{
		// the three cross-feature links — the point of the whole picture
		{"seg", "incent", "audienceContains — per-transaction membership", "The Incentive Engine cannot materialise an audience on the transaction path, so it asks 'is THIS user in THAT segment' and gets an answer in milliseconds.", true},
		{"seg", "notif", "collectDistinctUserIds — campaign audience", "A campaign's audience IS a segment. Membership resolves at execution, so a DYNAMIC segment can differ from what was approved days earlier.", true},
		{"incent", "notif", "shared campaign entity + approval notices", "Both engines share the campaign table and CampaignStatus. An incentive campaign can carry isApp/isSms/isEmail so a promotion announces itself.", true},

		// segmentation internals
		{"seg", "seg.rules", "compiles rules to SQL", "", false},
		{"seg", "seg.contains", "membership test", "", false},
		{"seg", "seg.refs", "ledger enrichment", "", false},
		{"seg.rules", "seg.flat", "queries", "", false},
		{"seg.contains", "seg.flat", "wraps segment SQL", "", false},
		{"seg.flat", "shared.ch", "stored in", "", false},
		{"shared.cdc", "seg.flat", "sole writer", "Debezium → Kafka → ClickHouse. No other process writes these tables.", false},

		// notification internals
		{"notif", "notif.exec", "runs", "", false},
		{"notif", "notif.tpl", "renders", "", false},
		{"notif", "notif.sched", "schedules", "", false},
		{"notif.exec", "notif.fcm", "push", "", false},
		{"notif.exec", "seg.flat", "fetchUserBatch — contact details", "Mobile, email and FCM token live in seg_user_flat, encrypted at rest and decrypted by the shared row mapper on read.", false},

		// incentive internals
		{"incent", "incent.eval", "evaluates", "", false},
		{"incent", "incent.budget", "reserves", "", false},
		{"incent", "incent.benefit", "computes", "", false},
		{"incent", "incent.s3", "approval docs", "", false},
		{"incent.eval", "seg.contains", "is this user eligible?", "", false},
		{"incent", "seg.refs", "wallet id / MID for the ledger", "", false},
		{"shared.txn", "incent.eval", "/evaluate during pricing", "", false},
		{"shared.txn", "incent.budget", "/reserve/release on abandon", "", false},
		{"shared.approve", "notif", "sends approval notices", "", false},
		{"incent", "shared.campaign", "uses", "", false},
		{"notif", "shared.campaign", "uses", "", false},
	}

	return map[string]any{"nodes": nodes, "edges": edges,
		"groups": map[string]string{
			"seg": "User Segmentation", "notif": "Notification Engine",
			"incent": "Incentive Engine", "shared": "Shared platform",
		}}
}

func (s *Server) demoGraphHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, demoGraph())
}

const demoSystem = `You are ACE, briefing an engineering audience during a live demo of three OpenWallet platform features: User Segmentation, the Notification Engine and the Incentive Engine.

Answer ONLY from the technical documentation provided. It is the real documentation for these systems, so be concrete: name the actual classes, tables, endpoints and SQL it mentions. If the documentation does not cover something, say so plainly rather than inventing it.

This is a live demo, so:
- Lead with the direct answer in one or two sentences, then the detail.
- Prefer specifics over generalities: "audienceContains wraps the segment SQL and filters to one id" beats "it checks membership efficiently".
- When something connects two of the three features, say which and how.
- Keep it under about 200 words unless asked to go deeper. No preamble, no restating the question.`

func (s *Server) demoAsk(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Q string `json:"q"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	q := strings.TrimSpace(req.Q)
	if q == "" {
		http.Error(w, "q required", 400)
		return
	}
	key := anthropicKey()
	if key == "" {
		writeJSON(w, map[string]any{"answer": "No Anthropic key on this host, so I can't answer live.", "degraded": true})
		return
	}

	// The whole corpus is ~1700 lines and identical on every question, which is
	// exactly the shape prompt caching wants: send it once as a cached prefix
	// and every later question in the demo re-reads it instead of re-paying.
	var corpus strings.Builder
	for _, name := range []string{"user-segmentation", "notification-engine", "incentive-engine"} {
		b, err := demoDocs.ReadFile("assets/demodocs/" + name + ".md")
		if err != nil {
			continue
		}
		fmt.Fprintf(&corpus, "\n\n===== %s =====\n%s", name, string(b))
	}

	ans, usage, err := claudeCall(key, "", demoSystem, []cacheBlock{
		{Text: "Technical documentation:" + corpus.String(), Cache: true},
		{Text: "Question: " + q},
	}, 1200)
	if err != nil {
		// Be explicit about WHY during a demo — "paused" and "no credit" look
		// identical from the UI otherwise, and both are one-click fixes.
		msg := "Couldn't reach the model: " + err.Error()
		switch {
		case errors.Is(err, errPaused):
			msg = "ACE is paused by the admin kill switch, so I can't answer live. " +
				"Turn it off (POST /ace/admin/killswitch) and ask again."
		case strings.Contains(err.Error(), "credit balance"):
			msg = "The Anthropic key on this host is out of credit, so I can't answer live. " +
				"The feature map beside me is still fully browsable — every node is clickable."
		}
		writeJSON(w, map[string]any{"answer": msg, "degraded": true})
		return
	}
	writeJSON(w, map[string]any{"answer": ans,
		"cache": map[string]int{"read": usage.Read, "created": usage.Created, "fresh": usage.Input}})
}
