package main

import (
	"errors"
	"testing"

	"github.com/vivaui/viva/app"
)

func TestAISecretsHeadlessNeverUsesNativeStore(t *testing.T) {
	t.Setenv("VIVA_HEADLESS", "1")
	store := newAISecrets(t.TempDir())
	if value, err := store.Load(); err != nil || value != "" {
		t.Fatal("headless load", err)
	}
	if err := store.Store(t.Name()); !errors.Is(err, app.ErrSecretStoreUnavailable) {
		t.Fatal("headless store must be unavailable", err)
	}
	if err := store.Delete(); err != nil {
		t.Fatal("headless delete", err)
	}
	if store.provider("first").account == store.provider("second").account || store.provider("first").account == store.account {
		t.Fatal("provider credential records are shared")
	}
	if value, err := store.LoadProvider("first"); err != nil || value != "" {
		t.Fatal("headless provider load", err)
	}
	if err := store.StoreProvider("first", t.Name()); !errors.Is(err, app.ErrSecretStoreUnavailable) {
		t.Fatal("headless provider store", err)
	}
	if err := store.DeleteProvider("first"); err != nil {
		t.Fatal(err)
	}
	if other := newAISecrets(t.TempDir()); other.account == store.account {
		t.Fatal("independent data directories share credentials")
	}
}
