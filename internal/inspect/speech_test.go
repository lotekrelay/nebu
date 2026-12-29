package inspect

import (
	"archive/zip"
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/lotekrelay/nebu/pkg/blueprint"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// An inspector over a fake hub that knows every runtime, as the daemon's does
func speechInspector(t *testing.T, repos map[string]map[string][]byte) *Inspector {
	t.Helper()
	i := hubInspector(t, hub(t, repos), nil)
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	i.Runtimes = rts
	i.Builder.ArchKinds = rts.ArchKinds()
	return i
}

// A checkpoint whose runtime loads its repository as published takes the weight groups below it as parts, none
// of them called required, and a group with no config of its own is not said to lack one
func TestSpeechPartsOfARepositoryLoadedAsPublished(t *testing.T) {
	files := map[string][]byte{
		"lm/talker/model.pth":      []byte("PK"),
		"lm/talker/extra/lora.pt":  []byte("PK"),
		"lm/talker/params.json":    []byte(`{}`),
		"autoencoder/generator.pt": []byte("PK"),
	}
	i := speechInspector(t, map[string]map[string][]byte{"someone/talker": files})
	_, model, err := i.Resolve(context.Background(), "hf", "someone/talker", "")
	if err != nil {
		t.Fatal(err)
	}
	model.Task = "text-to-speech"
	g, err := i.Group(context.Background(), nil, model, "model")
	if err != nil {
		t.Fatal(err)
	}
	d := &v1.Descriptor{FormatId: g.FormatID, Group: g.Name, Kind: v1.ModelKind_MODEL_KIND_SPEECH}
	parts, said := i.speechParts(model.GetRepo(), i.Formats.Groups(model), g, d)
	if names := groupNames(parts); !slices.Equal(names, []string{"lora"}) || len(said) != 0 {
		t.Fatalf("parts %v said %v", names, said)
	}
	for _, p := range slices.DeleteFunc(i.languagePicks(blueprint.Get(blueprint.Speech), g), func(p Pick) bool { return p.Err != nil }) {
		if p.Fill.Slot != blueprint.SlotWeights {
			t.Fatalf("a group of weights alone lists its weights alone: %v", p.Fill.Slot)
		}
	}
}

// Speech and transcription are kinds apart. Weights that say nothing of themselves are a speech model in a repository
// filed as speech, and a transcription model in one filed as transcribing, which speech runtimes that transcribe nothing
// are no runtimes for. A speech model filed under both is both.
func TestSpeechAndTranscriptionAreFiledApart(t *testing.T) {
	ctx := context.Background()
	speaks, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	if f, err := zw.Create("model/data.pkl"); err != nil {
		t.Fatal(err)
	} else if _, err := f.Write([]byte{0x80, 0x02, '}', '.'}); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	weights := map[string][]byte{"model.pt": buf.Bytes()}
	st := map[string][]byte{"model.safetensors": safetensors(tensor{"w", "F16", []uint64{4, 4}}), "config.json": []byte(`{}`)}
	i := speechInspector(t, map[string]map[string][]byte{"someone/talker": weights, "someone/listener": st, "someone/both": weights})
	serves := func(rt runtimes.Runtime, d *v1.Descriptor) bool {
		return slices.ContainsFunc(runtimes.Kinds(rt), func(k v1.ModelKind) bool { return slices.Contains(speechKinds(d), k) })
	}
	for _, c := range []struct {
		repo, task string
		tags       []string
		want       []v1.ModelKind
	}{
		{"someone/talker", "text-to-speech", nil, []v1.ModelKind{speaks}},
		{"someone/listener", "automatic-speech-recognition", nil, []v1.ModelKind{hears}},
		{"someone/both", "text-to-speech", []string{"automatic-speech-recognition"}, []v1.ModelKind{speaks, hears}},
	} {
		src, model, err := i.Resolve(ctx, "hf", c.repo, "")
		if err != nil {
			t.Fatal(err)
		}
		model.Task, model.Tags = c.task, c.tags
		g, err := i.Group(ctx, src, model, "")
		if err != nil {
			t.Fatalf("%s: %v", c.repo, err)
		}
		d, err := i.Describe(ctx, src, model, g)
		if err != nil {
			t.Fatalf("%s: %v", c.repo, err)
		}
		if got := speechKinds(d); !slices.Equal(got, c.want) {
			t.Fatalf("%s is %v, want %v", c.repo, got, c.want)
		}
		talks, listens := slices.Contains(c.want, speaks), slices.Contains(c.want, hears)
		if serves(runtimes.VLLM{}, d) != listens || serves(runtimes.VLLMOmni{}, d) != talks || !serves(runtimes.AudioCpp{}, d) || serves(runtimes.LlamaCpp{}, d) {
			t.Fatalf("%s: vllm %v, vllm-omni %v, audiocpp %v, llamacpp %v", c.repo, serves(runtimes.VLLM{}, d), serves(runtimes.VLLMOmni{}, d), serves(runtimes.AudioCpp{}, d), serves(runtimes.LlamaCpp{}, d))
		}
	}
}

// Every kind a descriptor names
func speechKinds(d *v1.Descriptor) []v1.ModelKind {
	if len(d.GetKinds()) > 0 {
		return d.GetKinds()
	}
	return []v1.ModelKind{d.GetKind()}
}
