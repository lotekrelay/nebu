package slots

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func TestSlotSealedSecretsLifecycleAndFKPreservation(t *testing.T) {
	ctx := context.Background()
	n := newSlotNode(t, ctx)
	sealer := db.NewEphemeralSealer()
	n.slots.Sealer = sealer

	// Register a custom runtime declaring a secret param and a normal param.
	rt, err := runtimes.NewCustomSpecRuntime(&v1.CustomRuntimeSpec{
		Id:   "secret-worker",
		Name: "Secret Worker",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/true",
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Params: []*v1.Param{
			{Name: "reviewer_route", Type: v1.ParamType_PARAM_TYPE_STRING, Ref: v1.ParamRef_PARAM_REF_ROUTE},
			{Name: "api_key", Type: v1.ParamType_PARAM_TYPE_SECRET},
			{Name: "webhook_secret", Type: v1.ParamType_PARAM_TYPE_SECRET},
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.instances.Runtimes.SetCustom(rt); err != nil {
		t.Fatal(err)
	}

	// Capture every event published to the bus to verify plaintext secrets never leak.
	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()
	var (
		pubMu     sync.Mutex
		published []*v1.Event
	)
	sub := n.slots.Events.Subscribe(subCtx, nil)
	go func() {
		for ev := range sub.Events() {
			pubMu.Lock()
			published = append(published, ev)
			pubMu.Unlock()
		}
	}()

	// Create slot with one secret in Secrets and one passed in Params (extracted automatically).
	created, err := n.slots.Create(ctx, &v1.CreateSlotRequest{
		Name:      "radar",
		RuntimeId: "secret-worker",
		Params: map[string]string{
			"reviewer_route": "astra",
			"webhook_secret": "whsec_super_secret_1",
		},
		Secrets: map[string]string{
			"api_key": "sk-top-secret-42",
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, leaked := created.GetParams()["api_key"]; leaked {
		t.Fatalf("api_key leaked into Slot.Params: %v", created.GetParams())
	}
	if _, leaked := created.GetParams()["webhook_secret"]; leaked {
		t.Fatalf("webhook_secret leaked into Slot.Params: %v", created.GetParams())
	}
	if created.GetParams()["reviewer_route"] != "astra" {
		t.Fatalf("reviewer_route = %q, want astra", created.GetParams()["reviewer_route"])
	}
	keys := slices.Clone(created.GetSecretKeys())
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"api_key", "webhook_secret"}) {
		t.Fatalf("SecretKeys = %v, want [api_key webhook_secret]", keys)
	}

	// Decrypted secrets match stored plaintext.
	gotSecrets, err := n.slots.SlotSecrets(ctx, created.GetId())
	if err != nil {
		t.Fatalf("SlotSecrets: %v", err)
	}
	if gotSecrets["api_key"] != "sk-top-secret-42" || gotSecrets["webhook_secret"] != "whsec_super_secret_1" {
		t.Fatalf("SlotSecrets = %v", gotSecrets)
	}

	// Routine PutSlot update (e.g. description/state update) must NOT trigger SQLite ON DELETE CASCADE on slot_secrets.
	updated, err := n.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:          created.GetId(),
		Description: "updated description",
		RuntimeId:   "secret-worker",
		Params:      map[string]string{"reviewer_route": "astra-v2"},
	})
	if err != nil {
		t.Fatalf("Update (metadata only): %v", err)
	}
	if updated.GetDescription() != "updated description" {
		t.Fatalf("description = %q", updated.GetDescription())
	}
	gotAfterMeta, err := n.slots.SlotSecrets(ctx, created.GetId())
	if err != nil {
		t.Fatalf("SlotSecrets after metadata update: %v", err)
	}
	if gotAfterMeta["api_key"] != "sk-top-secret-42" || gotAfterMeta["webhook_secret"] != "whsec_super_secret_1" {
		t.Fatalf("secrets wiped on routine slot update: %v", gotAfterMeta)
	}

	// Rotate one secret and clear the other.
	updated2, err := n.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:           created.GetId(),
		Description:  "updated description",
		RuntimeId:    "secret-worker",
		Params:       map[string]string{"reviewer_route": "astra-v2"},
		Secrets:      map[string]string{"api_key": "sk-rotated-99"},
		ClearSecrets: []string{"webhook_secret"},
	})
	if err != nil {
		t.Fatalf("Update (rotate+clear): %v", err)
	}
	if !slices.Equal(updated2.GetSecretKeys(), []string{"api_key"}) {
		t.Fatalf("SecretKeys after clear = %v, want [api_key]", updated2.GetSecretKeys())
	}
	gotAfterRotate, err := n.slots.SlotSecrets(ctx, created.GetId())
	if err != nil {
		t.Fatalf("SlotSecrets after rotate: %v", err)
	}
	if gotAfterRotate["api_key"] != "sk-rotated-99" {
		t.Fatalf("api_key = %q, want sk-rotated-99", gotAfterRotate["api_key"])
	}
	if _, stillThere := gotAfterRotate["webhook_secret"]; stillThere {
		t.Fatalf("webhook_secret was not cleared: %v", gotAfterRotate)
	}

	// Reload from DB to verify persistence across daemon restart.
	listed, err := n.db.ListSlots(ctx)
	if err != nil {
		t.Fatalf("db.ListSlots: %v", err)
	}
	var found *v1.Slot
	for _, s := range listed {
		if s.GetId() == created.GetId() {
			found = s
		}
	}
	if found == nil || !slices.Equal(found.GetSecretKeys(), []string{"api_key"}) {
		t.Fatalf("reloaded slot SecretKeys = %v", found.GetSecretKeys())
	}
	if _, leaked := found.GetParams()["api_key"]; leaked {
		t.Fatalf("api_key persisted into slot_params")
	}

	// Give event listener a brief moment and verify zero secret plaintext appeared on the EventBus.
	time.Sleep(25 * time.Millisecond)
	pubMu.Lock()
	snapshot := slices.Clone(published)
	pubMu.Unlock()
	for _, ev := range snapshot {
		raw := ev.String()
		for _, secret := range []string{"sk-top-secret-42", "whsec_super_secret_1", "sk-rotated-99"} {
			if strings.Contains(raw, secret) {
				t.Fatalf("secret %q leaked onto EventBus: %s", secret, raw)
			}
		}
	}

	// Deleting the slot cascades and cleans up slot_secrets.
	if _, err := n.slots.Delete(ctx, created.GetId(), true); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	afterDelete, err := n.db.SlotSecretKeys(ctx, created.GetId())
	if err != nil {
		t.Fatalf("SlotSecretKeys after delete: %v", err)
	}
	if len(afterDelete) != 0 {
		t.Fatalf("expected slot_secrets to cascade delete, still had %v", afterDelete)
	}
}
