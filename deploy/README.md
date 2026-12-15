# Deploying on one Ubuntu VM

How ACE ran in production on a single small EC2 box (2 vCPU / 8 GB), behind Caddy for HTTPS.

| File | What it runs |
|---|---|
| `arcadedb.service` | ArcadeDB graph store on 127.0.0.1 (Java 21, 1 GB heap) |
| `ace-go.service` | the ACE server (`go build -o ~/ace-server ./cmd/ace`) on 127.0.0.1:8091 |
| `Caddyfile` | TLS + reverse proxy to ACE, plus the AMP payment demo routes |

`~/.ace-go.env` (chmod 600) holds `ARCADEDB_ROOT_PASSWORD`, `ANTHROPIC_API_KEY` and the other keys.
The TeamLens and AMP companions have their own `deploy/` folders in their repos.

```bash
sudo cp deploy/*.service /etc/systemd/system/ && sudo systemctl daemon-reload
sudo systemctl enable --now arcadedb ace-go
sudo cp deploy/Caddyfile /etc/caddy/Caddyfile && sudo systemctl reload caddy
```
