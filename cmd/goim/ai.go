package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"

	"github.com/vivaui/viva/app"
)

// A separate account per data directory also isolates native integration runs.
// Headless tests inject memory secrets and never use this adapter.
type aiSecrets struct{ account string }

func newAISecrets(dataDir string) aiSecrets {
	return aiSecrets{account: fmt.Sprintf("%x", sha256.Sum256([]byte(dataDir)))}
}

const aiSecretService = "dev.goim.ai.model"

func (s aiSecrets) Load() (string, error) {
	if os.Getenv("VIVA_HEADLESS") == "1" {
		return "", nil
	}
	key, err := app.LoadSecretIfUnlocked(aiSecretService, s.account)
	if errors.Is(err, app.ErrSecretNotFound) || errors.Is(err, app.ErrSecretStoreUnavailable) {
		return "", nil
	}
	return string(key), err
}

func (s aiSecrets) Store(key string) error {
	if os.Getenv("VIVA_HEADLESS") == "1" {
		return app.ErrSecretStoreUnavailable
	}
	if len(key) > app.MaxSecretSize {
		return errors.New("AI credential exceeds native secret store capacity")
	}
	return app.StoreSecret(aiSecretService, s.account, []byte(key))
}
func (s aiSecrets) Delete() error {
	if os.Getenv("VIVA_HEADLESS") == "1" {
		return nil
	}
	return app.DeleteSecret(aiSecretService, s.account)
}

func (s aiSecrets) provider(id string) aiSecrets {
	return aiSecrets{account: fmt.Sprintf("%s/%x", s.account, sha256.Sum256([]byte(id)))}
}
func (s aiSecrets) LoadProvider(id string) (string, error) { return s.provider(id).Load() }
func (s aiSecrets) StoreProvider(id, key string) error     { return s.provider(id).Store(key) }
func (s aiSecrets) DeleteProvider(id string) error         { return s.provider(id).Delete() }

func (s aiSecrets) mcp(name string) aiSecrets           { return s.provider("mcp/" + name) }
func (s aiSecrets) LoadMCP(name string) (string, error) { return s.mcp(name).Load() }
func (s aiSecrets) StoreMCP(name, value string) error   { return s.mcp(name).Store(value) }
func (s aiSecrets) DeleteMCP(name string) error         { return s.mcp(name).Delete() }
