package runtimes

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestCustomSpecUniversalSDKFeatures(t *testing.T) {
	spec := &v1.CustomRuntimeSpec{
		Id:   "minicpmo-test",
		Name: "MiniCPM-o Test",
		Launch: &v1.CustomLaunchSpec{
			Command: "python3",
			Args: []string{
				"{{.BundleDir}}/server.py",
				"--model", "{{.ModelPath}}",
				"--dir", "{{.ModelDir}}",
				"--repo", "{{.ModelInfo.Repo}}",
				"--group", "{{.ModelInfo.Group}}",
				"--format", "{{.ModelInfo.FormatID}}",
				"--route", "{{.RouteName}}",
				"--port", "{{.Port}}",
			},
			Model:        v1.CustomModelMode_CUSTOM_MODEL_MODE_REQUIRED,
			SkipTemplate: true,
		},
		Ports: []*v1.CustomPort{
			{Name: "http", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Expose: []*v1.CustomExpose{
			{Port: "http", ModelRoute: true, WireFlavor: v1.ApiFlavor_API_FLAVOR_OPENAI},
		},
		Capabilities:     []string{"completion", "realtime", "vision", "tools"},
		InputModalities:  []string{"text", "audio", "image", "video"},
		OutputModalities: []string{"text", "audio"},
		Protocols: []*v1.ProtocolEndpoint{
			{
				Id:           "openai.realtime",
				Transport:    "websocket",
				Port:         "http",
				Path:         "/v1/realtime",
				Subprotocols: []string{"realtime", "nebu.stream.v1"},
				MimeTypes:    []string{"audio/pcm", "image/jpeg"},
			},
		},
		Realtime: &v1.CustomRealtime{
			Enabled:         true,
			Path:            "/v1/realtime",
			Subprotocols:    []string{"realtime"},
			StreamEnvelope:  true,
			VoiceResolution: ptrBool(true),
			InputChannels:   []string{"audio", "camera", "screen"},
			OutputChannels:  []string{"audio", "text"},
			TextToggle:      true,
			StreamingTools:  true,
		},
		Speech: &v1.CustomSpeech{
			Enabled:    true,
			Reference:  true,
			SampleRate: 24000,
			Chats:      true,
		},
		Transcription: &v1.CustomTranscription{
			Enabled:   true,
			Languages: []string{"en", "zh"},
		},
		Inject: &v1.CustomInject{
			Gateway:        true,
			Tools:          true,
			NebuTools:      v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_READ_ONLY,
			Control:        []string{"host", "routes", "voices"},
			Blobs:          true,
			LaunchManifest: true,
		},
		Interface: &v1.CustomInterface{
			ManifestPath: "/_nebu/manifest.json",
			Surfaces: []*v1.CustomSurface{
				{Id: "monitor", Label: "Live Monitor", Kind: "tab", Port: "http", Path: "/monitor"},
			},
		},
		Params: []*v1.Param{
			{Name: "bg_route", Type: v1.ParamType_PARAM_TYPE_STRING, Ref: v1.ParamRef_PARAM_REF_ROUTE, RefFilter: "completion"},
			{Name: "api_key", Type: v1.ParamType_PARAM_TYPE_SECRET},
		},
	}

	errs, warnings := ValidateCustomSpec(spec)
	if len(errs) != 0 {
		t.Fatalf("expected valid spec, got errors: %v (warnings: %v)", errs, warnings)
	}

	rt, err := NewCustomSpecRuntime(spec, "/custom/minicpmo-test")
	if err != nil {
		t.Fatalf("NewCustomSpecRuntime: %v", err)
	}
	desc := Describe(rt)
	if desc.GetModelMode() != "required" {
		t.Fatalf("Describe.ModelMode = %q, want required", desc.GetModelMode())
	}

	// Verify RealtimeServer trait extraction.
	rtraits := rt.Realtime(nil, nil)
	if rtraits == nil || !rtraits.StreamEnvelope || !rtraits.VoiceResolution || !rtraits.TextToggle || !rtraits.StreamingTools || rtraits.Path != "/v1/realtime" {
		t.Fatalf("unexpected RealtimeTraits: %+v", rtraits)
	}

	// Verify Launch template rendering ({{.ModelPath}}, {{.ModelDir}}, {{.ModelInfo.*}}, {{.RouteName}}) and NEBU_MODEL_* env vars.
	launch := Launch{
		Name:      "omni-1",
		Host:      "127.0.0.1",
		Port:      18080,
		Ports:     map[string]int{"http": 18080},
		BundleDir: "/custom/minicpmo-test",
		StateDir:  "/state/omni-1",
		Model: &v1.StoredModel{
			SourceId: "hf",
			Repo:     "openbmb/MiniCPM-o-5_5",
			Group:    "bf16",
			FormatId: "safetensors",
			Path:     "/store/hf/openbmb/MiniCPM-o-5_5/bf16",
		},
		Artifacts: map[string]string{
			"weights": "/store/hf/openbmb/MiniCPM-o-5_5/bf16/model.safetensors",
		},
	}
	cmd, err := rt.Launch(launch)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	wantArgs := []string{
		"/custom/minicpmo-test/server.py",
		"--model", "/store/hf/openbmb/MiniCPM-o-5_5/bf16/model.safetensors",
		"--dir", "/store/hf/openbmb/MiniCPM-o-5_5/bf16",
		"--repo", "openbmb/MiniCPM-o-5_5",
		"--group", "bf16",
		"--format", "safetensors",
		"--route", "omni-1",
		"--port", "18080",
	}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("Args = %v, want %v", cmd.Args, wantArgs)
	}
	for k, want := range map[string]string{
		"NEBU_MODEL_PATH":   "/store/hf/openbmb/MiniCPM-o-5_5/bf16/model.safetensors",
		"NEBU_MODEL_DIR":    "/store/hf/openbmb/MiniCPM-o-5_5/bf16",
		"NEBU_MODEL_SOURCE": "hf",
		"NEBU_MODEL_REPO":   "openbmb/MiniCPM-o-5_5",
		"NEBU_MODEL_GROUP":  "bf16",
		"NEBU_MODEL_FORMAT": "safetensors",
	} {
		if got := cmd.Env[k]; got != want {
			t.Fatalf("Env[%s] = %q, want %q", k, got, want)
		}
	}

	// Verify Inventory + PopulateAudioInventory populates capabilities, directional modalities, protocols, surfaces, and audio.realtime.
	inv, err := rt.Inventory(launch, nil)
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	PopulateAudioInventory(rt, nil, nil, nil, inv)
	for _, wantCap := range []string{"completion", "realtime", "vision", "tools"} {
		if !slices.Contains(inv.GetCapabilities(), wantCap) {
			t.Fatalf("Inventory.Capabilities = %v, missing %q", inv.GetCapabilities(), wantCap)
		}
	}
	if !slices.Contains(inv.GetInputModalities(), "video") || !slices.Contains(inv.GetOutputModalities(), "audio") {
		t.Fatalf("Inventory modalities mismatch: in=%v out=%v", inv.GetInputModalities(), inv.GetOutputModalities())
	}
	if len(inv.GetProtocols()) < 1 || inv.GetProtocols()[0].GetId() != "openai.realtime" {
		t.Fatalf("Inventory.Protocols = %v", inv.GetProtocols())
	}
	if inv.GetAudio().GetRealtime() == nil || !inv.GetAudio().GetRealtime().GetStreamEnvelope() || !inv.GetAudio().GetRealtime().GetStreamingTools() {
		t.Fatalf("Inventory.Audio.Realtime missing: %+v", inv.GetAudio())
	}
	if len(inv.GetCustom().GetSurfaces()) != 1 || inv.GetCustom().GetSurfaces()[0].GetId() != "monitor" {
		t.Fatalf("Inventory.Custom.Surfaces = %v", inv.GetCustom().GetSurfaces())
	}
}

func ptrBool(v bool) *bool { return &v }

func TestValidateCustomSpecRejectsInvalidSDKFields(t *testing.T) {
	bad := &v1.CustomRuntimeSpec{
		Id:     "bad-sdk",
		Launch: &v1.CustomLaunchSpec{Command: "echo", Model: v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE},
		Params: []*v1.Param{
			{Name: "tok", Type: v1.ParamType_PARAM_TYPE_SECRET, Default: "hardcoded-nope"},
		},
		Inject: &v1.CustomInject{
			NebuTools: v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_ALLOWLIST,
			Control:   []string{"bogus_scope"},
		},
		Protocols: []*v1.ProtocolEndpoint{
			{Id: "", Transport: "carrier_pigeon", Port: "missing_port"},
		},
		Interface: &v1.CustomInterface{
			Surfaces: []*v1.CustomSurface{
				{Id: "", Kind: "invalid_kind", Port: "missing_port"},
			},
		},
	}
	errs, warnings := ValidateCustomSpec(bad)
	joined := strings.Join(errs, "\n")
	for _, want := range []string{
		"secret",
		"bogus_scope",
		"surfaces",
	} {
		if !strings.Contains(strings.ToLower(joined), want) {
			t.Fatalf("expected validation error mentioning %q, got:\n%s", want, joined)
		}
	}
	if !strings.Contains(strings.ToLower(strings.Join(warnings, "\n")), "nebu_tool_allowlist") {
		t.Fatalf("expected validation warning mentioning nebu_tool_allowlist, got: %v", warnings)
	}
}
