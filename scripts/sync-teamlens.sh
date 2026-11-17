#!/usr/bin/env bash
# Re-mine all git repos into TeamLens's teamlens.db and ship it to the EC2 so
# ACE's agents stay live as people push commits. ACE's own poller + agent-
# refresh (both ~30m) then re-embed the new data into ArcadeDB automatically.
#
# Run by cron (see install below). Fast path: ACE_FOCUS=0 (git mining only, no
# Claude focus summaries) so it's quick + cheap; ACE regenerates per-agent
# personas itself.
set -uo pipefail

TL=/home/sagar-uniyal/team-lens
KEY=/home/sagar-uniyal/.ssh/id_rsa
# Box address: shared config, env override wins. See ~/.ace-ec2.env (no Elastic IP on the
# instance, so the public IP moves on every stop/start). The env value is captured BEFORE the
# file is sourced, otherwise sourcing would overwrite the override it is meant to respect.
_ace_ec2_override="${ACE_EC2:-}"
[ -f "${HOME}/.ace-ec2.env" ] && . "${HOME}/.ace-ec2.env"
ACE_EC2="${_ace_ec2_override:-${ACE_EC2:-16.171.46.219}}"
EC2="${ACE_EC2}"
LOG=/home/sagar-uniyal/ace-go/scripts/sync.log
stamp(){ date -Is; }

{
  echo "== $(stamp) sync start =="
  # 1) re-mine git → teamlens.db
  cd "$TL" || exit 1
  ACE_FOCUS=0 ./.venv/bin/python -c "from app.ingest import run_ingest; import json; print('ingest:', json.dumps(run_ingest()))" 2>&1 | tail -2

  # 2) ship to EC2
  if scp -o StrictHostKeyChecking=no -o ConnectTimeout=20 -i "$KEY" \
        "$TL/data/teamlens.db" "ubuntu@${EC2}:/home/ubuntu/teamlens.db" 2>&1; then
    echo "$(stamp) shipped teamlens.db -> ${EC2}"
  else
    echo "$(stamp) SCP FAILED (EC2 IP changed? set ACE_EC2=<ip>)"
  fi
  echo "== $(stamp) sync done =="
} >> "$LOG" 2>&1
