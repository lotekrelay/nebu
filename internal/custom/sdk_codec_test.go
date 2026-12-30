package custom

import (
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestYAMLCodecUniversalSDKRoundTrip(t *testing.T) {
	raw := `
id: omni-sdk
name: Omni SDK Runtime
launch:
  driver: process
  command: python3
  args: ["{{.BundleDir}}/server.py", "--model", "{{.ModelPath}}"]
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
capabilities: [completion, realtime, vision]
input_modalities: [text, audio, image, video]
output_modalities: [text, audio]
protocols:
  - id: nebu.duplex
    transport: websocket
    port: http
    path: /v1/realtime
    subprotocols: [realtime, nebu.stream.v1]
    features_json:
      unit_ms: 1000
      proactive: true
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
transcription:
  enabled: true
  languages: [en]
inject:
  gateway: true
  tools: true
  nebu_tools: read_only
  control: [host, routes, voices, events]
  blobs: true
  launch_manifest: true
interface:
  manifest_path: /_nebu/manifest.json
  surfaces:
    - id: hud
      label: Live HUD
      kind: tab
      port: http
      path: /hud
params:
  - name: fallback_route
    label: Fallback Route
    type: string
    ref: route
    ref_filter: completion
  - name: webhook_key
    label: Webhook Key
    type: secret
`
	spec, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if !spec.GetLaunch().GetSkipTemplate() {
		t.Fatal("expected skip_template=true")
	}
	if spec.GetInject().GetNebuTools() != v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_READ_ONLY {
		t.Fatalf("nebu_tools = %v", spec.GetInject().GetNebuTools())
	}
	if len(spec.GetParams()) != 2 {
		t.Fatalf("params len = %d", len(spec.GetParams()))
	}
	if spec.GetParams()[0].GetRef() != v1.ParamRef_PARAM_REF_ROUTE {
		t.Fatalf("param[0].ref = %v, want ROUTE", spec.GetParams()[0].GetRef())
	}
	if spec.GetParams()[1].GetType() != v1.ParamType_PARAM_TYPE_SECRET {
		t.Fatalf("param[1].type = %v, want SECRET", spec.GetParams()[1].GetType())
	}
	if !strings.Contains(spec.GetProtocols()[0].GetFeaturesJson(), `"unit_ms":1000`) {
		t.Fatalf("features_json = %q", spec.GetProtocols()[0].GetFeaturesJson())
	}

	out, err := MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	text := string(out)
	for _, want := range []string{"type: secret", "ref: route", "nebu_tools: read_only"} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected short enum %q in marshaled YAML:\n%s", want, text)
		}
	}
	rt2, err := ParseYAML(out)
	if err != nil {
		t.Fatalf("round-trip ParseYAML: %v", err)
	}
	if !rt2.GetRealtime().GetStreamEnvelope() || !rt2.GetRealtime().GetStreamingTools() || !rt2.GetTranscription().GetEnabled() || len(rt2.GetInterface().GetSurfaces()) != 1 {
		t.Fatalf("round-trip mismatch: %+v", rt2)
	}
}
