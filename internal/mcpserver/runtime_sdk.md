# Nebu Universal Runtime SDK & Extensible Proxy

Nebu separates **what a workload is** (a custom runtime bundle + `runtime.yaml`) from **how clients, tools, models, and UIs talk to it**. Whether a runtime serves a full-duplex omnimodal agent (`MiniCPM-o`), a scheduled background worker (`ai-radar`), a 3D mesh/CAD generator, a custom inference fork, or a future protocol that does not exist yet, it plugs directly into Nebu's daemon, gateway proxy, and web UI through one uniform contract.

---

<!-- topic:yaml -->
## 1. Mental Model & `runtime.yaml` Schema

| Concept | Role |
|---|---|
| **Runtime** | Executable specification (`<custom_dir>/<id>/runtime.yaml` + bundle scripts/binaries in `{{.BundleDir}}`). Declares launch mode, params, capabilities, protocols, surfaces, and SDK bridge grants. |
| **Model** | Stored weight artifacts in Nebu's model store (`source_id`, `repo`, `group`, `format_id`). Pull arbitrary repositories verbatim via `pull_model` with `raw: true` (`format_id: "raw"`). |
| **Slot** | Persistent named reservation tying together a runtime, optional stored model, typed params, sealed secrets, devices/memory limits, route policies, and persistent workspace (`{{.StateDir}}`). |
| **Route** | Live gateway address (named after the slot or standalone instance) reachable via standard OpenAI/Anthropic/Ollama `/v1/*` paths, `/v1/realtime`, and the universal `/v1/routes/{route}/...` proxy. |

### `launch.model` Modes
- `required` — Loads local weights from Nebu's store. Injects `{{.ModelPath}}`, `{{.ModelDir}}`, `{{.ModelInfo.*}}`, and `NEBU_MODEL_*`.
- `optional` — Can run with or without a stored model.
- `none` — Does not load local weights (e.g. orchestrators/workers calling other Nebu routes). Nebu hides the model picker on Launch; declare typed `ref: route` params instead of binding a dummy model.

### Exact `CustomRuntimeSpec` YAML Fields (strict schema — unknown fields are rejected)

All enum fields accept short lowercase names (e.g. `process`, `required`, `loopback`, `openai`, `gateway`, `on_failure`, `read_only`, `secret`, `route`).

- **Top-level (`CustomRuntimeSpec`)**: `id`, `name`, `description`, `launch`, `ports`, `expose`, `lifecycle`, `interface`, `inject`, `params`, `requirements`, `speech`, `capabilities`, `input_modalities`, `output_modalities`, `protocols`, `realtime`, `transcription`
- **`launch` (`CustomLaunchSpec`)**: `driver` (`process|container`), `command`, `args` (`[]string`), `workdir`, `env` (`map[string]string`), `model` (`optional|required|none`), `stdin` (`bool`), `image`, `container_args` (`[]string`), `mounts` (`[]string`), `gpu` (`bool`), `prepare_command`, `prepare_args`, `prepare_timeout_ms`, `install_binaries`, `skip_template` (`bool`)
- **`ports[]` (`CustomPort`)**: `name`, `protocol` (`http|h2c|grpc|tcp|udp`), `bind` (`loopback|host|ephemeral|fixed`), `port` (`0..65535`)
- **`expose[]` (`CustomExpose`)**: `port`, `http_path`, `strip_prefix`, `http_host`, `listen`, `direct`, `model_route` (`bool`), `wire_flavor` (`openai|anthropic|ollama|sdcpp|opaque`), `rewrite_model`, `auth` (`gateway|none`), `websocket` (`bool`, default true)
- **`capabilities`**: open `[]string` (e.g. `completion`, `chat`, `tools`, `vision`, `audio`, `video`, `speech`, `transcription`, `realtime`, `images`, `videos`, `3d`, or any custom tag)
- **`input_modalities` / `output_modalities`**: open `[]string` (e.g. `text`, `audio`, `image`, `video`, `mesh/gltf`, `sensor/imu`)
- **`protocols[]` (`ProtocolEndpoint`)**: `id`, `transport` (`http|sse|websocket|h2c|grpc|webrtc|tcp|udp`), `port`, `path`, `subprotocols` (`[]string`), `mime_types` (`[]string`), `features_json` (string or YAML object)
- **`realtime` (`CustomRealtime`)**: `enabled` (`bool`), `path` (default `"/v1/realtime"`), `subprotocols` (`[]string`, default `["realtime"]`), `stream_envelope` (`bool`), `voice_resolution` (`bool`, default true), `input_channels` (`[]string`), `output_channels` (`[]string`), `chats` (`bool`, default true), `text_toggle` (`bool`), `streaming_tools` (`bool`)
- **`speech` (`CustomSpeech`)**: `enabled` (`bool`), `reference` (`bool`), `transcript` (`bool`), `instructions` (`bool`, default true), `language` (`bool`), `streams` (`bool`), `seeds` (`bool`), `extras` (`bool`), `any_voice` (`bool`), `sample_rate` (default `24000`), `formats` (`[]string`), `languages` (`[]string`), `voices` (`[]ModelVoice`: `name`, `label`, `language`, `gender`, `description` — no `id` field), `voices_path` (default `"/v1/audio/voices"`, `"none"` to disable), `chats` (`bool`, default false), `wire` (`""|lift_all|llamacpp|audiocpp|audiocpp_ref`) *(note: there is no `default_voice` field on `speech`; expose a default voice via a `params` entry with `ref: voice`)*
- **`transcription` (`CustomTranscription`)**: `enabled` (`bool`), `languages` (`[]string`), `translates` (`bool`), `streams` (`bool`), `timestamps` (`bool`), `wav_only` (`bool`), `formats` (`[]string`), `chats` (`bool`, default false)
- **`inject` (`CustomInject`)**: `gateway` (`bool`), `allowed_routes` (`[]string`), `tools` (`bool`), `blobs` (`bool`), `launch_manifest` (`bool`), `nebu_tools` (`none|read_only|allowlist|operate`), `nebu_tool_allowlist` (`[]string`), `control` (`[]string`: `host`, `routes`, `slots`, `instances`, `models`, `voices`, `events`, `*`)
- **`interface` (`CustomInterface`)**: `openapi_path`, `openapi_port`, `mcp_path`, `mcp_port`, `operations` (`[]CustomOperation`: `name`, `description`, `input_schema`, `read_only`, `port`, `method`, `path`, `input_encoding`, `output_media_type`, `stdin_template`, `until_regex`, `wait_ms`, `exec`, `timeout_ms`), `expose_as_tool_server` (`bool`), `manifest_path`, `manifest_port`, `surfaces` (`[]CustomSurface`: `id`, `label`, `kind`: `tab|panel|external`, `port`, `path`, `description`)
- **`lifecycle` (`CustomLifecycle`)**: `prepare` (`CustomPrepare`: `command`, `args`, `workdir`, `env`, `once` default true, `timeout_ms` default 3600000, `marker`, `driver`), `ready` (`CustomProbe`), `health` (`CustomProbe`), `stop` (`CustomStop`: `signal`, `stdin`, `port`, `http_method`, `http_path`, `exec`, `grace_ms`), `sleep` (`CustomSleep`: `port`, `sleep_method`, `sleep_path`, `wake_method`, `wake_path`), `restart_policy` (`on_failure|always|never`), `concurrency`, `metrics`, `metrics_port`, `reserve_bytes`, `startup_timeout_ms`
  - `CustomProbe` fields: `port`, `http_path`, `http_statuses`, `tcp`, `udp`, `grpc`, `log_match`, `exec`, `file`, `process_ms`, `interval_ms`, `slow_after_ms`, `timeout_ms`, `startup_timeout_ms`
- **`params[]` (`Param`)**: `name`, `type` (`string|int|float|bool|path|secret`), `default`, `description`, `choices`, `flag`, `env`, `label`, `unit`, `min`, `max`, `step`, `group`, `advanced`, `placeholder`, `ref` (`route|slot|model|voice|tool_server|runtime|device`), `ref_filter`, `multi` (`bool`)
  - **Sealed secrets (`type: secret`)**: must NOT specify `default`; stored AES-256-GCM encrypted in `slot_secrets`; never exposed in `Slot.params`, `Instance.params`, `Instance.command`, `EventBus`, or captured logs; delivered to the running process exclusively via `GET $NEBU_SELF_URL/secrets`.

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
capabilities: [completion, realtime, speech, transcription, vision, tools]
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
      description: Live duplex session inspector
lifecycle:
  prepare:
    command: "{{.BundleDir}}/bootstrap.sh"
    once: true
  ready:
    port: http
    http_path: /health
  restart_policy: on_failure
params:
  - name: voice
    label: Default voice
    type: string
    ref: voice
    description: Optional default saved Nebu voice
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

---

<!-- topic:launch -->
## 2. Template Variables, Environment Variables & `NEBU_LAUNCH_FILE`

### Go Template Variables (`ArgScope` — available in `command`, `args`, `workdir`, `env`, `prepare.*`)

| Expression | Meaning |
|---|---|
| `{{.Model}}` / `{{.ModelPath}}` | Resolved path to model weights file or model directory |
| `{{.ModelDir}}` | Directory containing the model's weights |
| `{{.ModelInfo.SourceID}}`, `{{.ModelInfo.Repo}}`, `{{.ModelInfo.Group}}`, `{{.ModelInfo.FormatID}}`, `{{.ModelInfo.Kind}}`, `{{.ModelInfo.Architecture}}`, `{{.ModelInfo.Quantization}}`, `{{.ModelInfo.Digest}}`, `{{.ModelInfo.Path}}` | Structured stored-model metadata |
| `{{.Artifacts.<role>}}` | Artifact path map (`weights`, `weights_dir`, `mmproj`, etc.) |
| `{{.RouteName}}` / `{{.Name}}` | Slot or instance route name |
| `{{.InstanceID}}`, `{{.SlotID}}` | Instance and slot IDs |
| `{{.Host}}`, `{{.Port}}`, `{{.Ports.<name>}}` | Primary bind host/port and named port map (`{{index .Ports "my-port"}}` if hyphenated) |
| `{{.BundleDir}}`, `{{.StateDir}}`, `{{.CacheDir}}`, `{{.TmpDir}}`, `{{.WorkDir}}` | Runtime bundle and persistent slot directories |
| `{{.Params.<key>}}` / `{{.Param "key"}}` | Resolved value of a parameter |
| `{{.Devices}}` | Slice of pinned device IDs (helper funcs: `env`, `join`) |

### Environment Variables Exported to Custom Runtimes

Always exported:
- `NEBU_INSTANCE_ID`, `NEBU_INSTANCE_NAME`, `NEBU_ROUTE_NAME`, `NEBU_RUNTIME_ID`, `NEBU_SLOT_ID`
- `NEBU_HOST`, `NEBU_PORT`, `NEBU_PORT_<UPPER_NAME>` (one per declared port; non-alphanumeric chars replaced with `_`)
- `NEBU_BUNDLE_DIR`, `NEBU_STATE_DIR`, `NEBU_CACHE_DIR`, `NEBU_TMP_DIR`
- `NEBU_DEVICES` (comma-separated pinned device IDs when pinned)
- `NEBU_MODEL_FILE`, `NEBU_MODEL_PATH`, `NEBU_MODEL_DIR`, `NEBU_MODEL_SOURCE`, `NEBU_MODEL_REPO`, `NEBU_MODEL_GROUP`, `NEBU_MODEL_FORMAT`, `NEBU_ARTIFACTS_JSON` (when launched with a stored model)
- `NEBU_LIFECYCLE_PHASE` (`"prepare"` during `lifecycle.prepare` hook)
- `NEBU_RUNTIME_TOKEN` — ephemeral bearer token scoped to this instance (revoked on stop)
- `NEBU_SELF_URL` — `http://127.0.0.1:<port>/_runtime/self`

Exported when granted via `inject`:
- `NEBU_GATEWAY_URL` (`inject.gateway: true`) — `http://127.0.0.1:<port>/_runtime/gateway`
- `NEBU_TOOLS_URL` & `NEBU_TOOLS_MCP_URL` (`inject.tools: true` or `inject.nebu_tools != none`) — `/_runtime/tools` and `/_runtime/tools/mcp`
- `NEBU_CONTROL_URL` (`inject.control` non-empty) — `http://127.0.0.1:<port>/_runtime/control`
- `NEBU_BLOBS_URL` (`inject.blobs: true`) — `http://127.0.0.1:<port>/_runtime/blobs`
- `NEBU_LAUNCH_FILE` (`inject.launch_manifest: true`) — path to a `0600` JSON manifest written before launch

### Exact `NEBU_LAUNCH_FILE` JSON Schema

```json
{
  "instance_id": "a1b2c3d4e5f6",
  "name": "minicpmo",
  "route_name": "minicpmo",
  "slot_id": "ce5d5f2a39b9",
  "runtime_id": "minicpmo",
  "ports": { "http": 43380 },
  "bundle_dir": "/data/custom/minicpmo",
  "state_dir": "/data/state/ce5d5f2a39b9",
  "cache_dir": "/data/state/ce5d5f2a39b9/cache",
  "tmp_dir": "/data/state/ce5d5f2a39b9/tmp",
  "artifacts": { "weights": "...", "weights_dir": "..." },
  "params": { "accel": "true", "voice": "narrator" },
  "devices": ["GPU-..."],
  "secret_keys": ["webhook_secret"],
  "env": { "NEBU_SELF_URL": "http://127.0.0.1:8484/_runtime/self" },
  "model_info": {
    "source_id": "huggingface",
    "repo": "openbmb/MiniCPM-o-5_5",
    "group": "default",
    "format_id": "raw",
    "kind": "language",
    "architecture": "...",
    "quantization": "",
    "modalities": ["text"],
    "digest": "...",
    "model_path": "...",
    "model_dir": "..."
  },
  "refs": {
    "background_route": { "kind": "route", "value": "gpt-6.3-astra", "name": "gpt-6.3-astra", "route_base": "/v1/routes/gpt-6.3-astra", "state": "ready", "owner_kind": "instance", "owner_id": "..." },
    "voice": { "kind": "voice", "value": "narrator", "name": "narrator", "sample_path": "/_runtime/control/voices/narrator/sample" }
  }
}
```

Resolved `refs.<param>` fields by `ParamRef` kind (an array of objects when `multi: true`):
- `route`: `kind`, `value`, `route_base` (`"/v1/routes/<val>"`), `name`, `state`, `owner_kind`, `owner_id`
- `slot`: `kind`, `value`, `id`, `name`, `runtime_id`, `state`
- `model`: `kind`, `value`, `source_id`, `repo`, `group`, `format_id`, `path`
- `voice`: `kind`, `value`, `name`, `sample_path` (`"/_runtime/control/voices/<val>/sample"`)
- `tool_server`: `kind`, `value`, `name`
- `runtime`: `kind`, `value`, `id`
- `device`: `kind`, `value`, `id`, `name`, `vendor`

---

<!-- topic:bridge -->
## 3. Loopback SDK Bridge (`/_runtime/*`)

Authenticate every request with `Authorization: Bearer $NEBU_RUNTIME_TOKEN` (loopback only; token is revoked immediately when the instance stops).

### Self-Reporting & Secrets (`$NEBU_SELF_URL` — always enabled)

| Method & Path | Request / Response |
|---|---|
| `PUT\|POST\|PATCH $NEBU_SELF_URL/inventory` | Body (`InventoryPatch` JSON): optional `context_length`, `quantization`, `accelerator`, `throughput_class`, `capabilities`, `input_modalities`, `output_modalities`, `modalities`, `protocols`, `surfaces`, `voices`, `reasoning`, `metadata`. Returns `200` `{ "inventory": ... }` and refreshes `/v1/models` live. (`interface.manifest_path` GET returns the same `InventoryPatch` shape on startup.) |
| `POST\|PUT\|PATCH $NEBU_SELF_URL/status` | Body: `{ "phase": "loading", "progress": 0.45, "message": "Loading vision tower" }` (`progress` in `0..1`, shown in `/serve` and active task). Returns `200` `{ "ok": true }`. |
| `POST\|PUT\|PATCH $NEBU_SELF_URL/metrics` | Body: `{ "metrics": { "unit_ms": 420.5, "active_sessions": 1 } }` (or flat `{ "unit_ms": 420.5 }`). Returns `200` `{ "ok": true, "count": 2 }`. |
| `POST $NEBU_SELF_URL/notify` | Body: `{ "level": "info|success|warning|error", "title": "...", "body": "...", "link": "...", "blob_id": "...", "data": ... }`. Emits `EVENT_KIND_RUNTIME_NOTIFICATION` live UI toast. Returns `202` `{ "ok": true }`. |
| `GET $NEBU_SELF_URL/secrets` | Returns `200` (`Cache-Control: no-store`) `{ "secrets": { "<name>": "<plaintext>" } }`. |

### Control-Plane Introspection (`$NEBU_CONTROL_URL` — scoped by `inject.control`)

Grant scopes in `inject.control`: `host`, `routes`, `slots`, `instances`, `models`, `voices`, `events`, or `*`. All control endpoints are `GET`.

| Endpoint | Scope | Response |
|---|---|---|
| `GET $NEBU_CONTROL_URL/host` | `host` | HostProfile protojson (devices, VRAM/RAM, NUMA, telemetry) |
| `GET $NEBU_CONTROL_URL/routes` | `routes` | `{ "routes": [ <Route protojson>, ... ] }` |
| `GET $NEBU_CONTROL_URL/slots` | `slots` | `{ "slots": [ <sanitized Slot protojson>, ... ] }` (secrets omitted) |
| `GET $NEBU_CONTROL_URL/instances` | `instances` | `{ "instances": [ <sanitized Instance protojson>, ... ] }` |
| `GET $NEBU_CONTROL_URL/models` | `models` | `{ "models": [ <StoredModel protojson>, ... ] }` |
| `GET $NEBU_CONTROL_URL/voices` | `voices` | `{ "voices": [{ "id", "name", "kind", "shared", "description", "model", "preset", "language", "instructions", "transcript", "speed", "params", "has_sample", "sample_path" }] }` |
| `GET $NEBU_CONTROL_URL/voices/{name_or_id}` | `voices` | Single voice metadata object (same fields as list item) |
| `GET $NEBU_CONTROL_URL/voices/{name_or_id}/sample` | `voices` | Raw reference audio bytes (`Content-Type: audio/wav`); `404` if voice has no clip |
| `GET $NEBU_CONTROL_URL/events?kinds=route,slot,...` | `events` | SSE stream (`id: <seq>\nevent: <kind>\ndata: <Event protojson>\n\n`), filtered to granted scopes |

### Tools & Nebu Operator Bridge (`$NEBU_TOOLS_URL`, `$NEBU_TOOLS_MCP_URL`)

- `inject.tools: true` exposes the slot's configured external MCP/tool servers (`profile.tool_servers`).
- `inject.nebu_tools` merges Nebu's own MCP tools into the same catalog:
  - `none` (default), `read_only` (read-only Nebu tools + optional `nebu_tool_allowlist`), `allowlist` (only `nebu_tool_allowlist`), `operate` (all Nebu MCP tools).
- **REST (`$NEBU_TOOLS_URL`)**:
  - `GET $NEBU_TOOLS_URL` → `{ "tools": [{ "name", "description", "schema", "read_only" }] }`
  - `POST $NEBU_TOOLS_URL/call` with `{ "name": "<tool>", "arguments": { ... } }` → `{ "failed": false, "parts": [...] }`
  - `POST $NEBU_TOOLS_URL/<tool>` with raw JSON arguments object → `{ "failed": false, "parts": [...] }`
- **Streamable HTTP MCP (`$NEBU_TOOLS_MCP_URL`)**:
  - `POST $NEBU_TOOLS_MCP_URL` JSON-RPC 2.0 supporting `initialize`, `notifications/initialized`, `tools/list`, and `tools/call` (`{ "jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": { "name": "...", "arguments": {...} } }` → `{ "jsonrpc": "2.0", "id": 1, "result": { "content": [...], "isError": false } }`).

### Gateway & Route Calling (`$NEBU_GATEWAY_URL`)

With `inject.gateway: true`, call any allowed Nebu route over HTTP, SSE, or WebSocket:
- `$NEBU_GATEWAY_URL/v1/chat/completions`, `$NEBU_GATEWAY_URL/v1/routes/{route}/...`, `$NEBU_GATEWAY_URL/v1/realtime?model=...`, `$NEBU_GATEWAY_URL/v1/models`.
- Restrict reachable routes with `inject.allowed_routes`. Call depth is tracked via `X-Nebu-Call-Depth` (max 8; `508 Loop Detected` if exceeded).

### Blobs (`$NEBU_BLOBS_URL` & `/v1/blobs/{id}`)

With `inject.blobs: true`:
- `POST $NEBU_BLOBS_URL?name=out.glb&ttl_seconds=3600&persistent=false&owner=<subject>` (or headers `X-Nebu-Blob-Name`, `X-Nebu-Blob-TTL`, `X-Nebu-Blob-Persistent`, `X-Nebu-Blob-Owner`, `X-Nebu-Ghost: 1`) with raw binary body (max 64 MiB).
- Returns `201 Created`: `{ "id", "uri": "nebu-blob://<id>", "path": "/_runtime/blobs/<id>", "gateway_path": "/v1/blobs/<id>", "name", "owner", "ghost", "content_type", "size_bytes", "persistent", "expires_at" }`.
- `GET` / `HEAD` / `DELETE $NEBU_BLOBS_URL/{id}` reads or deletes the blob from the runtime.
- `persistent=true` writes `<data_dir>/runtime-blobs/{id}.{bin,json}` (`0600`) so artifacts survive instance stop and daemon restart until `expires_at` (up to 24h). `X-Nebu-Ghost: 1` forces RAM-only storage with `Cache-Control: no-store`.
- Authenticated clients (including `/chat` resolving `nebu-blob://<id>`) fetch `GET /v1/blobs/{id}` (enforcing `owner` and `ghost` isolation).

---

<!-- topic:realtime -->
## 4. Universal Realtime WebSocket Protocol (`/v1/realtime`)

When a route declares `realtime.enabled: true` (or `vllm-omni` with `realtime` task), `GET /v1/realtime?model={route}` splices directly to the runtime's `realtime.path` (default `/v1/realtime`) with:
- Automatic wake-on-idle slot resolution
- Subprotocol negotiation against `realtime.subprotocols` (default `["realtime"]`; `/chat` sends `realtime.subprotocols` or `["realtime"]`)
- Query string forwarded with `model` rewritten to the route's served name (`ghost` stripped)
- `TRACE_KIND_REALTIME` recording and graceful `1012` close on daemon shutdown
- Note: `/chat` performs a plain HTTP `GET /v1/realtime?model={route}` preflight before WebSocket upgrade; Nebu's gateway handles that and returns `426 Upgrade Required` directly (the upstream only receives WebSocket upgrades).

### Nebu `/voices` Resolution on `session.update`

When `realtime.voice_resolution: true` (default) and the client sends a `session.update` text frame whose `session.audio.output.voice` (or `session.voice`) matches a saved Nebu `/voices` profile, Nebu injects `session.audio.output.reference` before forwarding upstream (and sets `session.audio.output.voice = preset` when the saved voice has a `preset`):

```json
{
  "type": "session.update",
  "session": {
    "instructions": "...",
    "output_modalities": ["audio"],
    "audio": {
      "input": {},
      "output": {
        "voice": "narrator",
        "reference": {
          "voice_id": "v_123",
          "name": "narrator",
          "kind": "cloned",
          "preset": "",
          "language": "en",
          "instructions": "Warm, calm delivery",
          "ref_text": "Transcript of the reference clip",
          "speed": 1.0,
          "ref_audio": "<base64-wav>",
          "ref_audio_media_type": "audio/wav"
        }
      }
    }
  }
}
```

### Exact Client → Runtime Events Sent by Nebu `/chat`

| Event `type` | Payload |
|---|---|
| `session.update` | `{ "type": "session.update", "session": { "instructions"?: "...", "output_modalities"?: ["audio"]\|["text"], "audio"?: { "input"?: { "turn_detection"?: null, "transcription"?: { "model": "..." } }, "output"?: { "voice"?: "...", "model"?: "...", "reference"?: { ... } } } } }` — sent on open and whenever the user toggles Spoken/Text mid-call |
| `conversation.item.create` | `{ "type": "conversation.item.create", "item": { "type": "message", "role": "user"\|"assistant", "content": [{ "type": "input_text"\|"output_text", "text": "..." }] } }` — sent for prior chat history on open and typed messages mid-call |
| `input_audio_buffer.append` | `{ "type": "input_audio_buffer.append", "audio": "<base64 24kHz PCM16LE mono>" }` — streamed continuously every ~100 ms while mic is unmuted |
| `input_stream.start` | `{ "type": "input_stream.start", "channel": "camera"\|"screen"\|"<custom>", "mime_type": "image/jpeg", "fps": 1 }` |
| `input_stream.append` | `{ "type": "input_stream.append", "channel": "camera"\|"screen"\|"<custom>", "mime_type": "image/jpeg", "encoding": "base64"\|"utf8"\|"json"\|"uri", "timestamp_ms": 1735540000000, "data": "<base64-jpeg>", "meta": { "width": 768, "height": 432 } }` |
| `input_stream.stop` | `{ "type": "input_stream.stop", "channel": "camera"\|"screen"\|"<custom>" }` |
| `response.create` | `{ "type": "response.create" }` — sent after a typed message (`conversation.item.create`) |
| `response.cancel` | `{ "type": "response.cancel" }` — sent on user barge-in or Interrupt button |
| `conversation.item.truncate` | `{ "type": "conversation.item.truncate", "event_id": "cut", "item_id": "...", "content_index": 0, "audio_end_ms": 1200 }` — optional; runtimes that don't track item truncation may ignore or emit `error` with `code: "unsupported_event"` |
| `conversation.item.retrieve` | `{ "type": "conversation.item.retrieve", "event_id": "cut", "item_id": "..." }` — optional companion to truncate |
| `tool_call.approval` | `{ "type": "tool_call.approval", "call_id": "...", "approved": true\|false }` — reply to `tool_call.approval_required` |

### Exact Runtime → Client Events Handled by Nebu `/chat`

| Event `type` | Payload & `/chat` Behavior |
|---|---|
| `input_audio_buffer.speech_started` | `{ "type": "input_audio_buffer.speech_started" }` — flushes browser audio playback (barge-in) and sets phase to Listening |
| `input_audio_buffer.speech_stopped` | `{ "type": "input_audio_buffer.speech_stopped" }` — sets phase to Thinking |
| `conversation.item.input_audio_transcription.completed` | `{ "type": "conversation.item.input_audio_transcription.completed", "transcript": "..." }` — records user turn in thread |
| `conversation.item.input_audio_transcription.failed` | `{ "type": "conversation.item.input_audio_transcription.failed", "error": { "message": "..." } }` — surfaces error toast |
| `conversation.item.deleted` | `{ "type": "conversation.item.deleted" }` — returns phase to Listening if nothing was spoken |
| `conversation.item.retrieved` | `{ "type": "conversation.item.retrieved", "item": { "id": "...", "content": [{ "transcript"?: "...", "text"?: "..." }] } }` — settles truncated turn text |
| `response.created` | `{ "type": "response.created" }` — begins a new assistant turn |
| `response.output_item.added` | `{ "type": "response.output_item.added", "item": { "id": "item_..." } }` — binds `item_id` |
| `response.output_audio_transcript.delta` / `response.output_text.delta` | `{ "type": "response.output_audio_transcript.delta", "item_id": "item_...", "delta": "..." }` — streams assistant text into `/chat` (proactive messages without `response.created` are tolerated) |
| `response.output_audio.delta` | `{ "type": "response.output_audio.delta", "item_id": "item_...", "delta": "<base64 24kHz PCM16LE mono>" }` — streams audio to browser speaker and sets phase to Speaking (muted if user toggled Spoken off) |
| `response.done` | `{ "type": "response.done", "response"?: { "status": "completed"\|"failed", "status_details"?: { "error"?: { "message": "..." } } } }` — settles assistant turn and returns phase to Listening |
| `output_stream.delta` | `{ "type": "output_stream.delta", "stream_id": "...", "channel": "artifact", "mime_type": "...", "encoding": "base64"\|"utf8"\|"json"\|"uri", "name"?: "...", "delta"?: "...", "data"?: "...", "meta"?: {...} }` — accumulates multi-chunk artifact |
| `output_stream.done` | `{ "type": "output_stream.done", "stream_id": "...", "channel": "artifact", "mime_type": "...", "encoding"?: "...", "name"?: "...", "uri"?: "nebu-blob://<id>", "data"?: "...", "meta"?: {...} }` — renders inline by MIME type (image, audio, video, JSON, text, download card, or sandboxed `<iframe sandbox="allow-scripts allow-forms">` for `text/html` / `application/xhtml+xml`) |
| `tool_call.started` | `{ "type": "tool_call.started", "call_id": "...", "name": "...", "arguments": {...} \| "..." }` — shows live running tool chip & records in turn history |
| `tool_call.approval_required` | `{ "type": "tool_call.approval_required", "call_id": "...", "name": "...", "arguments": {...} \| "..." }` — shows Run / Deny controls in `/chat` |
| `tool_call.completed` | `{ "type": "tool_call.completed", "call_id": "...", "name": "...", "arguments"?: ..., "result"?: ..., "failed"?: false, "error"?: { "message": "..." }, "took_ms"?: 42 }` — updates chip and persists into turn history |
| `session.metrics` | `{ "type": "session.metrics", "unit_ms"?: 310, "pending_units"?: 0, "ttfb_ms"?: 420, "metrics"?: { ... } }` — updates live latency pill in `/chat` |
| `error` | `{ "type": "error", "error": { "message": "...", "code"?: "...", "event_id"?: "..." } }` |

### Zero-Base64 Framed Binary WebSocket Messages (Both Directions)

Both Nebu's gateway and `/chat` support binary WebSocket frames encoded as:

```text
[2-byte big-endian uint16 headerLen][UTF-8 JSON header][raw payload bytes]
```

- **Inbound `input_stream.append`** (`encoding: "binary"`): raw JPEG/media bytes follow the JSON header.
- **Outbound `response.output_audio.delta`**: raw PCM16LE mono bytes follow the JSON header (`meta.sample_rate` optional, defaults to `24000`).
- **Outbound `output_stream.delta` / `output_stream.done`**: raw binary artifact bytes follow the JSON header.
- Unframed raw binary frames are also relayed untouched by the gateway for non-`/chat` clients.

---

<!-- topic:proxy -->
## 5. Generic Gateway Proxy & `/v1/models` Discovery

Every ready route is mounted automatically at:

```text
/v1/routes/{route}/{path...}
/v1/routes/{route}/ports/{port}/{path...}
```

- **Full gateway guarantees**: Auth (Bearer API key, session cookie, or WebSocket subprotocol `nebu-api-key.<key>`), CORS, route `Policy` (rate limit + burst, `max_in_flight`, request/upstream timeouts), weighted canary & least-loaded pool target resolution, wake-on-idle slot resolution, in-flight tracking, `TRACE_KIND_OTHER` traces, and mesh forwarding for both HTTP and WebSockets.
- Full-duplex HTTP/1.1, Server-Sent Events (zero-buffer flush), chunked streaming, h2c/gRPC, and arbitrary text + binary WebSockets with subprotocol negotiation.
- Sets `X-Forwarded-Prefix: /v1/routes/{route}[/ports/{port}]` and strips gateway auth headers before forwarding upstream.
- Zero path collision: multiple slots of the same runtime live cleanly at `/v1/routes/<slot-a>/...` and `/v1/routes/<slot-b>/...`.
- `GET /v1/models` and `GET /v1/models/{id}` advertise every route's `route_base`, `capabilities`, `protocols`, `surfaces`, and `inventory.{input_modalities, output_modalities, realtime}`.
- Specialized UI surfaces declared in `interface.surfaces` (`kind: tab|panel`) mount inside a sandboxed `<iframe>` tab in `/serve` served through `/v1/routes/{route}[/ports/{port}]{path}` with gateway auth and zero CORS setup.

---

<!-- topic:python -->
## 6. Minimal Python Runtime SDK Helper (`nebu_runtime.py`)

Drop this zero-dependency helper into any Python runtime bundle (`{{.BundleDir}}/nebu_runtime.py`):

```python
import json, os, urllib.parse, urllib.request

class NebuSDK:
    def __init__(self):
        self.token = os.environ.get("NEBU_RUNTIME_TOKEN", "")
        self.self_url = os.environ.get("NEBU_SELF_URL", "").rstrip("/")
        self.control_url = os.environ.get("NEBU_CONTROL_URL", "").rstrip("/")
        self.tools_url = os.environ.get("NEBU_TOOLS_URL", "").rstrip("/")
        self.tools_mcp_url = os.environ.get("NEBU_TOOLS_MCP_URL", "").rstrip("/")
        self.gateway_url = os.environ.get("NEBU_GATEWAY_URL", "").rstrip("/")
        self.blobs_url = os.environ.get("NEBU_BLOBS_URL", "").rstrip("/")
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

    def patch_inventory(self, patch: dict):
        return self._req("PUT", f"{self.self_url}/inventory", patch)

    def notify(self, title: str, body: str = "", level: str = "info", link: str = "", blob_id: str = ""):
        return self._req("POST", f"{self.self_url}/notify", {"level": level, "title": title, "body": body, "link": link, "blob_id": blob_id})

    def control(self, path: str):
        return self._req("GET", f"{self.control_url}/{path.lstrip('/')}")

    def voice_sample(self, name_or_id: str) -> bytes:
        key = urllib.parse.quote(name_or_id, safe="")
        return self._req("GET", f"{self.control_url}/voices/{key}/sample")

    def list_tools(self) -> list:
        return self._req("GET", self.tools_url).get("tools", [])

    def call_tool(self, name: str, arguments: dict):
        return self._req("POST", f"{self.tools_url}/call", {"name": name, "arguments": arguments})

    def put_blob(self, data: bytes, name: str, content_type: str = "application/octet-stream", ttl_seconds: int = 900, persistent: bool = False):
        q = urllib.parse.urlencode({"name": name, "ttl_seconds": ttl_seconds, "persistent": str(persistent).lower()})
        return self._req("POST", f"{self.blobs_url}?{q}", data, content_type)
```
