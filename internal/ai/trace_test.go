package ai

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"goim/internal/domain"
)

func TestTaskTraceBoundsRedactionAndRetention(t *testing.T) {
	secret := unique() + `"secret`
	detail := domain.AITaskDetail{TaskID: "../../" + unique()}
	appendTaskEvent(&detail, domain.AITaskEvent{Content: secret}, []string{secret})
	if strings.Contains(detail.Events[0].Content, secret) || detail.Events[0].At.IsZero() || detail.Events[0].ID == "" {
		t.Fatal("missing trace metadata or leaked secret")
	}
	for range 20 {
		appendTaskEvent(&detail, domain.AITaskEvent{Content: strings.Repeat("中文", 30000)}, nil)
	}
	total := 0
	for _, event := range detail.Events {
		total += len(event.Content)
		if !utf8.ValidString(event.Content) || len(event.Content) > traceEventLimit {
			t.Fatal("invalid bound")
		}
	}
	if total > traceContentLimit || !detail.Truncated {
		t.Fatal("trace was not bounded")
	}
	dir := t.TempDir()
	if err := saveTaskDetail(dir, detail); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadTaskDetail(dir, detail.TaskID)
	if err != nil || loaded.TaskID != detail.TaskID || len(loaded.Events) != len(detail.Events) {
		t.Fatal("trace not restored", err)
	}
	if filepath.Dir(tracePath(dir, detail.TaskID)) != filepath.Join(dir, "traces") {
		t.Fatal("unsafe task path")
	}
	if err := pruneTaskDetails(dir, []domain.AITask{{ID: detail.TaskID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTaskDetail(dir, detail.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := pruneTaskDetails(dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTaskDetail(dir, detail.TaskID); !os.IsNotExist(err) {
		t.Fatal("trace retained after clearing", err)
	}
}
