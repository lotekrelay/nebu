package services

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeSpeechRoutes struct {
	speech        []*v1.SpeechRoute
	defaultSpeech string
}

func (f fakeSpeechRoutes) SpeechRoutes() []*v1.SpeechRoute               { return f.speech }
func (f fakeSpeechRoutes) Transcribers() []*v1.TranscriptionRoute        { return nil }
func (f fakeSpeechRoutes) DefaultSpeechRoute() string                    { return f.defaultSpeech }
func (f fakeSpeechRoutes) DefaultTranscriptionRoute() string             { return "" }

func TestListSpeechRoutesAvailability(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	st, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	inst := &installs.Manager{
		DB:       database,
		Runtimes: rts,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	cust := &custom.Manager{
		Dir:      filepath.Join(dir, "custom"),
		StateDir: filepath.Join(dir, "state"),
		Runtimes: rts,
		Events:   events.New(),
	}
	if err := cust.Load(ctx); err != nil {
		t.Fatal(err)
	}

	routes := &fakeSpeechRoutes{}
	svc := NewVoiceService(nil, routes, nil, SpeechCapability(st, inst, rts, cust))

	check := func(want bool, msg string) {
		t.Helper()
		resp, err := svc.ListSpeechRoutes(ctx, connect.NewRequest(&v1.ListSpeechRoutesRequest{}))
		if err != nil {
			t.Fatalf("%s: ListSpeechRoutes: %v", msg, err)
		}
		if resp.Msg.GetAvailable() != want {
			t.Fatalf("%s: Available = %v, want %v", msg, resp.Msg.GetAvailable(), want)
		}
	}

	// Empty daemon with only non-speech model, non-speech install, and non-speech custom runtime stays false.
	check(false, "empty host")

	if err := st.WriteManifest(&v1.StoredModel{
		SourceId: "hf", Repo: "org/llm", Group: "Q4_K_M", FormatId: "gguf",
		Descriptor_: &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutInstall(ctx, &v1.Install{
		Id: "llama-1", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT,
		Path: "/bin/llama-server", Dir: dir, CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cust.Put(ctx, &v1.PutCustomRuntimeRequest{
		RawYaml: "id: plain-worker\nlaunch:\n  command: /bin/true\n",
	}); err != nil {
		t.Fatal(err)
	}
	check(false, "only language model, llamacpp install, and non-speech custom runtime")

	// 1. Valid custom runtime with speech.enabled=true enables voices.
	if _, err := cust.Put(ctx, &v1.PutCustomRuntimeRequest{
		RawYaml: "id: custom-tts\nlaunch:\n  command: /bin/true\nports:\n  - name: http\nexpose:\n  - port: http\n    model_route: true\nspeech:\n  enabled: true\n",
	}); err != nil {
		t.Fatal(err)
	}
	check(true, "valid custom speech runtime")
	if _, err := cust.Delete(ctx, "custom-tts", true); err != nil {
		t.Fatal(err)
	}
	check(false, "after deleting custom speech runtime")

	// 2. Stored speech model enables voices.
	if err := st.WriteManifest(&v1.StoredModel{
		SourceId: "hf", Repo: "org/tts", Group: "default", FormatId: "safetensors",
		Descriptor_: &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_SPEECH},
	}); err != nil {
		t.Fatal(err)
	}
	check(true, "stored speech model")
	if _, err := st.RemoveManifest("hf", "org/tts", "default"); err != nil {
		t.Fatal(err)
	}
	check(false, "after removing speech model")

	// 3. Installed built-in speech runtime enables voices.
	if err := database.PutInstall(ctx, &v1.Install{
		Id: "audio-1", RuntimeId: "audiocpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT,
		Path: "/bin/audiocpp_server", Dir: dir, CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	check(true, "installed audiocpp runtime")
	if _, err := database.DeleteInstall(ctx, "audio-1"); err != nil {
		t.Fatal(err)
	}
	check(false, "after removing audiocpp install")

	// 4. Ready or default speech route enables voices (e.g. relay or ad-hoc custom speech route).
	routes.defaultSpeech = "external-tts"
	check(true, "default speech route")
	routes.defaultSpeech = ""
	routes.speech = []*v1.SpeechRoute{{Name: "live-tts"}}
	check(true, "ready speech route")
}
