# Nebu Universal Runtime SDK & Extensible Proxy

Nebu separates **what a workload is** (a custom runtime bundle + `runtime.yaml`) from **how clients, tools, models, and UIs talk to it**. Whether a runtime serves a full-duplex omnimodal agent (`MiniCPM-o`), a scheduled background worker (`ai-radar`), a 3D mesh/CAD generator, a custom inference fork, or a future protocol that does not exist yet, it plugs directly into Nebu's daemon, gateway proxy, and web UI through one uniform contract.

---

## 1. Mental Model: Slots, Models, Runtimes, and Routes

| Concept | Role |
|---|---|
| **Runtime** | Executable specification (`runtime.yaml` + optional bundle scripts/binaries in `{{.BundleDir}}`). Declares launch mode, params, capabilities, protocols, surfaces, and SDK bridge grants. |
| **Model** | Stored weight artifacts in Nebu's model store (`source_id`, `repo`, `group`, `format_id`). |
| **Slot** | Persistent named reservation tying together a runtime, optional stored model, typed params, sealed secrets, devices/memory limits, route policies, and persistent workspace (`{{.StateDir}}`). |
| **Route** | Live gateway address (named after the slot or standalone instance) reachable via standard OpenAI/Anthropic/Ollama `/v1/*` paths, `/v1/realtime`, and the universal `/v1/routes/{route}/...` proxy. |

### `launch.model`: Model-Hosting vs. Model-Less Runtimes

- `launch.model: required` — The runtime loads local weights from Nebu's store (e.g., `MiniCPM-o`, custom `llama.cpp`, diffusion/3D engine). Launch requires a stored model and injects `{{.ModelPath}}`, `{{.ModelDir}}`, `{{.ModelInfo.*}}`, and `NEBU_MODEL_*`.
- `launch.model: optional` — Can run with or without a stored model.
- `launch.model: none` — The runtime does not load local weights itself (e.g., an agentic worker or aggregator calling another running Nebu route). Nebu hides the model picker on Launch; declare typed `ref: route` params instead of binding a dummy model.

---

## 2. `runtime.yaml` Reference

Drop a directory `<custom_dir>/<id>/runtime.yaml` (or create it via UI / `put_custom_runtime`). Nebu watches `<custom_dir>` live.

### Complete Example (Omnimodal Full-Duplex Agent)

```yaml
id: minicpmo
name: MiniCPM-o 5.5
description: Full-duplex audio + vision + screen agent with native /v1/realtime and Nebu tool bridge
launch:
  driver: process
  command: "{{.StateDir}}/.venv/bin/python"
  args:
    - "{{.BundleDir}}/server.py"
    - "--model"
    - "{{.ModelPath}}"
    - "--host"
    - "{{.Host}}"
    - "--port"
    - "{{.Port}}"
  model: required
  skip_template: true
ports:
  - name: http
    protocol: http
    bind: loopback
expose:
  - port: http
    model_route: true
    wire_flavor: openai
    auth: gateway
capabilities: [completion, realtime, speech, vision, tools]
input_modalities: [text, audio, image, video]
output_modalities: [text, audio]
protocols:
  - id: openai.realtime
    transport: websocket
    port: http
    path: /v1/realtime
    subprotocols: [realtime, nebu.stream.v1]
    mime_types: [audio/pcm, image/jpeg, application/json]
realtime:
  enabled: true
  path: /v1/realtime
  subprotocols: [realtime]
  stream_envelope: true
  voice_resolution: true
  input_channels: [audio, camera, screen]
  output_channels: [audio, text]
  text_toggle: true
  streaming_tools: true
speech:
  enabled: true
  reference: true
  sample_rate: 24000
  formats: [wav, pcm]
transcription:
  enabled: true
  languages: [en, zh]
inject:
  gateway: true
  tools: true
  nebu_tools: read_only
  control: [host, routes, voices]
  blobs: true
  launch_manifest: true
interface:
  manifest_path: /_nebu/manifest.json
  surfaces:
    - id: monitor
      label: Live Monitor
      kind: tab
      port: http
      path: /monitor
lifecycle:
  prepare:
    command: "{{.BundleDir}}/bootstrap.sh"
    once: true
  ready:
    port: http
    http_path: /health
  restart_policy: on_failure
params:
  - name: background_route
    label: Background reasoning route
    type: string
    ref: route
    ref_filter: completion
    description: Optional stronger Nebu route for delegating long-running tasks
  - name: webhook_secret
    label: Webhook token
    type: secret
    description: Stored sealed in Nebu DB; fetched at runtime from NEBU_SELF_URL/secrets
```

### Typed Parameters (`params`)

| Field | Values / Behavior |
|---|---|
| `type` | `string`, `int`, `float`, `bool`, `path`, `secret` |
| `ref` | `route`, `slot`, `model`, `voice`, `tool_server`, `runtime`, `device` — renders a native Nebu picker in `/serve` and resolves structured metadata into `NEBU_LAUNCH_FILE` (`refs`) |
| `ref_filter` | Optional filter string matching capability/modality/format/kind tokens (e.g. `completion`, `speech`, `gguf`) |
| `multi` | `true` to allow comma-separated multi-select values |

#### Sealed Secrets (`type: secret`)

- Cannot specify a plaintext `default`.
- Stored encrypted with AES-256-GCM in `slot_secrets` (keyed by `<data_dir>/secrets.key`).
- Never written to `slot_params`, `Slot.params`, `Instance.params`, `Instance.command`, `EventBus`, or process logs (all secret values are automatically scrubbed from captured stdout/stderr and command records).
- Returned to the running instance exclusively via `GET $NEBU_SELF_URL/secrets` (authenticated by `NEBU_RUNTIME_TOKEN`).

### Open Capabilities, Modalities, Protocols & Surfaces

- **`capabilities`**: Free-form capability strings (e.g. `completion`, `realtime`, `speech`, `transcription`, `vision`, `images`, `videos`, `3d`, `spatial`, `tools`, or any future domain string).
- **`input_modalities` / `output_modalities`**: Directional MIME or modality tags (e.g. `text`, `audio`, `image`, `video`, `mesh/gltf`, `pointcloud`, `sensor/imu`).
- **`protocols`**: Open list of `{ id, transport, port, path, subprotocols, mime_types, features_json }`. `transport` is one of `http`, `sse`, `websocket`, `h2c`, `grpc`, `webrtc`, `tcp`, `udp`.
- **`interface.manifest_path`**: Optional HTTP GET endpoint probed on the runtime at startup (`/_nebu/manifest.json`) so a runtime can dynamically self-report `capabilities`, `input_modalities`, `output_modalities`, `protocols`, `surfaces`, `operations`, `realtime`, and `speech` after inspecting loaded weights.
- **`interface.surfaces`**: Interactive web UI surfaces (`{ id, label, kind: tab|panel|external, port, path, icon }`). `tab` and `panel` render inside a sandboxed `<iframe>` tab on the instance panel in `/serve`, served through `/v1/routes/{route}[/ports/{port}]{path}` with gateway auth and zero CORS setup.

---

## 3. Template Variables, Environment Variables & `NEBU_LAUNCH_FILE`

### Command/Arg/Env Go Template Variables

| Expression | Meaning |
|---|---|
| `{{.ModelPath}}` | Resolved path to model weights file or model directory |
| `{{.ModelDir}}` | Directory containing the model's weights |
| `{{.ModelInfo.SourceID}}`, `{{.ModelInfo.Repo}}`, `{{.ModelInfo.Group}}`, `{{.ModelInfo.FormatID}}`, `{{.ModelInfo.Quantization}}` | Structured stored-model metadata |
| `{{.RouteName}}` / `{{.Name}}` | Slot or instance route name |
| `{{.Host}}`, `{{.Port}}`, `{{.PortOf "name"}}` | Primary host/port or named port |
| `{{.BundleDir}}`, `{{.StateDir}}`, `{{.CacheDir}}`, `{{.TmpDir}}` | Runtime bundle and persistent slot directories |
| `{{.Param "key"}}` | Resolved value of a non-secret parameter |

### Environment Variables Exported to Custom Runtimes

Always exported:
- `NEBU_INSTANCE_ID`, `NEBU_ROUTE_NAME`, `NEBU_RUNTIME_ID`, `NEBU_SLOT_ID`
- `NEBU_HOST`, `NEBU_PORT`, `NEBU_PORT_<NAME>`
- `NEBU_BUNDLE_DIR`, `NEBU_STATE_DIR`, `NEBU_CACHE_DIR`, `NEBU_TMP_DIR`
- `NEBU_MODEL_PATH`, `NEBU_MODEL_DIR`, `NEBU_MODEL_SOURCE`, `NEBU_MODEL_REPO`, `NEBU_MODEL_GROUP`, `NEBU_MODEL_FORMAT` (when launched with a stored model)
- `NEBU_RUNTIME_TOKEN` — ephemeral bearer token scoped to this instance (revoked on stop)
- `NEBU_SELF_URL` — `http://127.0.0.1:<port>/_runtime/self`

Exported when granted via `inject`:
- `NEBU_GATEWAY_URL` (`inject.gateway: true`) — `/_runtime/gateway`
- `NEBU_TOOLS_URL` & `NEBU_TOOLS_MCP_URL` (`inject.tools: true` or `inject.nebu_tools != none`) — `/_runtime/tools` and `/_runtime/tools/mcp`
- `NEBU_CONTROL_URL` (`inject.control` non-empty) — `/_runtime/control`
- `NEBU_BLOBS_URL` (`inject.blobs: true`) — `/_runtime/blobs`
- `NEBU_LAUNCH_FILE` (`inject.launch_manifest: true`) — path to a JSON manifest written before launch containing `instance_id`, `route_name`, `runtime_id`, `slot_id`, `bundle_dir`, `state_dir`, `ports`, `params` (secrets omitted), `secret_keys`, `devices`, `model_info`, and resolved `refs` (e.g. `refs.reviewer_route = { kind: "route", value: "gpt-6.3", route_base: "/v1/routes/gpt-6.3", ready: true, capabilities: [...] }`).

---

## 4. Loopback SDK Bridge (`/_runtime/*`)

Authenticate all calls with `Authorization: Bearer $NEBU_RUNTIME_TOKEN`.

### Self-Reporting & Secrets (`$NEBU_SELF_URL` — always enabled)

| Endpoint | Purpose |
|---|---|
| `PUT /_runtime/self/inventory` | Dynamically update/patch `capabilities`, `input_modalities`, `output_modalities`, `protocols`, `surfaces`, `metadata` on the live instance and route inventory |
| `POST /_runtime/self/status` | Report `{ phase, progress, message }` (0..1 progress bar shown in `/serve` and reflected on active task) |
| `POST /_runtime/self/metrics` | Report arbitrary numeric metrics `{ "unit_ms": 420.5, "active_sessions": 1 }` shown on the instance panel |
| `POST /_runtime/self/notify` | Publish `{ level: "info|success|warning|error", title, body, data }` onto Nebu's `EventBus` (`EVENT_KIND_RUNTIME_NOTIFICATION`), raising a live toast in the web UI |
| `GET /_runtime/self/secrets` | Fetch `{ "secrets": { "<name>": "<plaintext>" } }` for this instance's sealed secrets |

### Control-Plane Introspection (`$NEBU_CONTROL_URL` — scoped by `inject.control`)

Grant scopes in `inject.control`: `host`, `routes`, `slots`, `instances`, `models`, `voices`, `events`, or `*`.

| Endpoint | Required Scope | Returns |
|---|---|---|
| `GET /_runtime/control/host` | `host` | Live GPU/CPU/VRAM/RAM/NUMA host profile and active processes |
| `GET /_runtime/control/routes` | `routes` | All routes with states, capabilities, modalities, and `route_base` |
| `GET /_runtime/control/slots` | `slots` | Slot configurations and states (secrets never included) |
| `GET /_runtime/control/instances` | `instances` | Running and recent instances |
| `GET /_runtime/control/models` | `models` | Stored models in Nebu's catalog |
| `GET /_runtime/control/voices` | `voices` | Saved voice profiles from `/voices` |
| `GET /_runtime/control/voices/{name}` | `voices` | Single voice metadata (transcript, instructions, language, preset) |
| `GET /_runtime/control/voices/{name}/sample` | `voices` | Raw reference audio bytes (`audio/wav`) |
| `GET /_runtime/control/events?kinds=...` | `events` | Live Server-Sent Events (SSE) stream filtered to granted scopes |

### Tools & Nebu Operator Bridge (`$NEBU_TOOLS_URL`, `$NEBU_TOOLS_MCP_URL`)

- `inject.tools: true` exposes the slot's configured external MCP/tool servers (`GET /_runtime/tools`, `POST /_runtime/tools/call`, and Streamable HTTP MCP at `POST /_runtime/tools/mcp`).
- `inject.nebu_tools` merges Nebu's own built-in MCP tools directly into the same tool catalog:
  - `none` (default): none
  - `read_only`: read-only Nebu tools (`host_profile`, `list_routes`, `list_models`, `get_benchmark`, etc.)
  - `allowlist`: exact tool names listed in `inject.nebu_tool_allowlist`
  - `operate`: full Nebu MCP tool surface

### Gateway & Route Calling (`$NEBU_GATEWAY_URL`)

With `inject.gateway: true`, the runtime can call any allowed Nebu inference route or custom route over HTTP, SSE, or WebSocket via `/_runtime/gateway/v1/chat/completions`, `/_runtime/gateway/v1/routes/{route}/...`, `/_runtime/gateway/v1/realtime?model=...`, etc. Restrict reachable routes with `inject.allowed_routes`. Call depth is tracked via `X-Nebu-Call-Depth` (max 8) to prevent recursive loops.

### Blobs (`$NEBU_BLOBS_URL` & `/v1/blobs/{id}`)

With `inject.blobs: true`:
- `POST /_runtime/blobs?name=out.glb&ttl_seconds=3600&persistent=false&owner=<user>` returns `{ id, uri: "nebu-blob://<id>", path, gateway_path: "/v1/blobs/<id>", content_type, size_bytes, name, owner, ghost, persistent, expires_at }`.
- `persistent=true` writes blobs to `<data_dir>/runtime-blobs/` so artifacts survive instance stop and daemon restarts until `expires_at` (up to 24h). Passing `X-Nebu-Ghost: 1` forces RAM-only ephemeral storage with `Cache-Control: no-store`.
- Authenticated gateway clients (including `/chat` via `nebu-blob://<id>` URIs) download artifacts at `GET /v1/blobs/{id}` (enforcing `owner` and `ghost` isolation).
- Non-persistent blobs are automatically cleaned up when the instance stops.

---

## 5. Generic Gateway Proxy & `/v1/models` Discovery

Every ready route is mounted at:

```text
/v1/routes/{route}/{path...}
/v1/routes/{route}/ports/{port}/{path...}
```

Capabilities:
- **Full gateway guarantees**: Auth (Bearer API key, session cookie, or WebSocket subprotocol `nebu-api-key.<key>`), CORS, route `Policy` (rate limit, `max_in_flight`, request/upstream timeouts), weighted canary & least-loaded pool target resolution, wake-on-idle slot resolution, in-flight tracking, `TRACE_KIND_OTHER` traces, and mesh forwarding for both HTTP and WebSockets.
- Full-duplex HTTP/1.1, Server-Sent Events (zero-buffer flush), chunked streaming, h2c/gRPC, and arbitrary text + binary WebSockets with subprotocol negotiation.
- Sets `X-Forwarded-Prefix: /v1/routes/{route}[/ports/{port}]` and strips credentials before forwarding upstream.
- Zero path collision: two slots running the same runtime (`minicpmo-a`, `minicpmo-b`) live cleanly at `/v1/routes/minicpmo-a/...` and `/v1/routes/minicpmo-b/...`.

`GET /v1/models` and `GET /v1/models/{id}` advertise every route's `route_base`, `capabilities`, `protocols`, `surfaces`, and `inventory.{input_modalities, output_modalities, realtime}`.

---

## 6. Universal Realtime Stream Protocol (`/v1/realtime`)

When a route declares `realtime.enabled: true` (or `vllm-omni` with `realtime` task), `/v1/realtime?model={route}` splices directly to the runtime's configured `realtime.path` (default `/v1/realtime`) with subprotocol negotiation, wake-on-idle, `TRACE_KIND_REALTIME` tracing, and graceful `1012` close on daemon shutdown.

### Nebu `/voices` Resolution on `session.update`

When `realtime.voice_resolution: true` (default) and the client sends `session.update` containing `session.audio.output.voice = "<saved-voice-name>"`, Nebu resolves the voice from `/voices` and injects `session.audio.output.reference`:

```json
{
  "name": "narrator",
  "ref_audio": "<base64-wav>",
  "media_type": "audio/wav",
  "ref_text": "Transcript of the reference clip",
  "instructions": "Warm, calm delivery",
  "language": "en"
}
```

### Omnimodal Stream Events (Backwards-Compatible OpenAI Realtime Extension)

Standard OpenAI Realtime events (`session.update`, `input_audio_buffer.append`, `conversation.item.create`, `response.create`, `response.cancel`, `response.output_audio.delta`, `response.output_audio_transcript.delta`, `response.output_text.delta`, `response.done`) work unchanged. Nebu's `/chat` UI also natively supports:

- **Inbound multi-channel streams (Client → Runtime)**:
  - `input_stream.start`: `{ type, channel: "camera"|"screen"|..., mime_type, fps }`
  - `input_stream.append`: `{ type, channel, mime_type, encoding: "base64"|"utf8"|"json"|"uri", timestamp_ms, data, meta }`
  - `input_stream.stop`: `{ type, channel }`
- **Outbound arbitrary artifacts (Runtime → Client)**:
  - `output_stream.delta`: `{ type, stream_id, channel, mime_type, encoding, name, delta, meta }`
  - `output_stream.done`: `{ type, stream_id, channel, mime_type, encoding, name, uri: "nebu-blob://<id>", data, meta }` — rendered inline in `/chat` by MIME type (image, audio, video, JSON, text, or downloadable file card).
- **Non-blocking duplex tool calls**:
  - `tool_call.started`: `{ type, call_id, name, arguments }`
  - `tool_call.approval_required`: `{ type, call_id, name, arguments }` → prompts Run / Deny in `/chat`
  - `tool_call.approval` (Client → Runtime): `{ type, call_id, approved: true|false }`
  - `tool_call.completed`: `{ type, call_id, name, result, failed, took_ms }`
- **Live telemetry**:
  - `session.metrics`: `{ type, unit_ms, pending_units, ttfb_ms, metrics: { ... } }`
- **Binary WebSocket frames (zero-base64 framing)**: Both the gateway and `/chat` (`encodeStreamFrame` / `decodeStreamFrame`) support binary WebSocket frames formatted as `[2-byte big-endian uint16 headerLen][UTF-8 JSON header][raw payload bytes]` for `input_stream.append`, `response.output_audio.delta` (raw PCM16LE), and `output_stream.delta`/`done`. Unframed raw binary frames are also relayed untouched by the gateway.
- **Sandboxed rich widgets**: Emitting `output_stream.done` with `mime_type: "text/html"` renders inside a sandboxed `<iframe>` (`sandbox="allow-scripts allow-forms"`, without `allow-same-origin`) directly in `/chat`.

---

## 7. Minimal Python Runtime SDK Helper (`nebu_runtime.py`)

Drop this zero-dependency helper into any Python runtime bundle (`{{.BundleDir}}/nebu_runtime.py`):

```python
import json, os, urllib.request

class NebuSDK:
    def __init__(self):
        self.token = os.environ.get("NEBU_RUNTIME_TOKEN", "")
        self.self_url = os.environ.get("NEBU_SELF_URL", "")
        self.control_url = os.environ.get("NEBU_CONTROL_URL", "")
        self.tools_url = os.environ.get("NEBU_TOOLS_URL", "")
        self.gateway_url = os.environ.get("NEBU_GATEWAY_URL", "")
        self.blobs_url = os.environ.get("NEBU_BLOBS_URL", "")
        self.manifest = self._load_manifest()

    def _load_manifest(self):
        path = os.environ.get("NEBU_LAUNCH_FILE", "")
        if path and os.path.exists(path):
            with open(path, "r", encoding="utf-8") as f:
                return json.load(f)
        return {}

    def _req(self, method, url, body=None, content_type="application/json"):
        data = json.dumps(body).encode() if isinstance(body, (dict, list)) else body
        headers = {"Authorization": f"Bearer {self.token}"}
        if data is not None:
            headers["Content-Type"] = content_type
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        with urllib.request.urlopen(req, timeout=30) as resp:
            raw = resp.read()
            ct = resp.headers.get("Content-Type", "")
            return json.loads(raw) if "json" in ct else raw

    def secrets(self) -> dict:
        return self._req("GET", f"{self.self_url}/secrets").get("secrets", {})

    def set_status(self, phase: str, progress: float = 0.0, message: str = ""):
        return self._req("POST", f"{self.self_url}/status", {"phase": phase, "progress": progress, "message": message})

    def set_metrics(self, metrics: dict):
        return self._req("POST", f"{self.self_url}/metrics", {"metrics": metrics})

    def notify(self, title: str, body: str = "", level: str = "info"):
        return self._req("POST", f"{self.self_url}/notify", {"level": level, "title": title, "body": body})

    def control(self, path: str):
        return self._req("GET", f"{self.control_url}/{path.lstrip('/')}")

    def list_tools(self) -> list:
        return self._req("GET", self.tools_url).get("tools", [])

    def call_tool(self, name: str, arguments: dict):
        return self._req("POST", f"{self.tools_url}/call", {"name": name, "arguments": arguments})

    def put_blob(self, data: bytes, name: str, content_type: str = "application/octet-stream", ttl_seconds: int = 900):
        return self._req("POST", f"{self.blobs_url}?name={name}&ttl_seconds={ttl_seconds}", data, content_type)
```
