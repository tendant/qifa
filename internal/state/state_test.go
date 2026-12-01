package state

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreSnapshotAndLatestSuccessful(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.AppendDeployment(Deployment{
		ID:        "1",
		Service:   "app",
		Version:   "v1",
		Image:     "img:v1",
		Status:    StatusSucceeded,
		StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendEvent(Event{
		ID:           "e1",
		DeploymentID: "1",
		EventType:    "test",
		Message:      "ok",
		CreatedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}

	deployments, events, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(deployments) != 1 || len(events) != 1 {
		t.Fatalf("unexpected snapshot sizes: %d %d", len(deployments), len(events))
	}

	latest, err := store.LatestSuccessful("app")
	if err != nil {
		t.Fatal(err)
	}
	if latest.Version != "v1" {
		t.Fatalf("unexpected version: %s", latest.Version)
	}
}

func TestObserveSeesEveryRecord(t *testing.T) {
	store, err := NewStore(t.TempDir() + "/state.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	store.Observe(func(d *Deployment, e *Event) {
		switch {
		case d != nil && e == nil:
			seen = append(seen, "deployment "+string(d.Status))
		case e != nil && d == nil:
			seen = append(seen, "event "+e.EventType)
		default:
			t.Errorf("observe got d=%v e=%v", d, e)
		}
	})
	store.AppendDeployment(Deployment{ID: "1", Status: StatusPending})
	store.AppendEvent(Event{DeploymentID: "1", EventType: "deployed"})
	store.AppendDeployment(Deployment{ID: "1", Status: StatusSucceeded})
	if got := strings.Join(seen, ","); got != "deployment Pending,event deployed,deployment Succeeded" {
		t.Fatalf("seen %s", got)
	}
}
