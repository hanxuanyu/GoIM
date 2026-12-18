package ai

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"goim/internal/domain"
)

const traceContentLimit = 2 << 20
const traceEventLimit = 128 << 10
const traceEventCount = 4096

func redactTaskText(text string, secrets []string) string {
	values := slices.Clone(secrets)
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, secret := range values {
		if secret == "" {
			continue
		}
		encoded, _ := json.Marshal(secret)
		if len(encoded) > 2 {
			text = strings.ReplaceAll(text, string(encoded[1:len(encoded)-1]), "[REDACTED]")
		}
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
		// Also remove the token when a server echoes only the credential portion.
		if strings.HasPrefix(secret, "Bearer ") && len(secret) > 7 {
			text = strings.ReplaceAll(text, strings.TrimPrefix(secret, "Bearer "), "[REDACTED]")
		}
	}
	return text
}

func traceClip(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit], true
}

func appendTaskEvent(detail *domain.AITaskDetail, event domain.AITaskEvent, secrets []string) {
	detail.Revision++
	if len(detail.Events) >= traceEventCount {
		detail.Truncated = true
		return
	}
	used := 0
	for _, previous := range detail.Events {
		used += len(previous.Content)
	}
	event.Content = redactTaskText(event.Content, secrets)
	event.Tool = redactTaskText(event.Tool, secrets)
	event.CallID = redactTaskText(event.CallID, secrets)
	event.Server = redactTaskText(event.Server, secrets)
	limit := min(traceEventLimit, max(0, traceContentLimit-used))
	event.Content, event.Truncated = traceClip(event.Content, limit)
	if event.Truncated {
		detail.Truncated = true
	}
	if event.At.IsZero() {
		event.At = time.Now()
	}
	if event.ID == "" {
		event.ID = fmt.Sprintf("event-%d", detail.Revision)
	}
	detail.Events = append(detail.Events, event)
}

func tracePath(dir, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(dir, "traces", fmt.Sprintf("%x.json", sum[:]))
}

func saveTaskDetail(dir string, detail domain.AITaskDetail) error {
	path := tracePath(dir, detail.TaskID)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".trace-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func loadTaskDetail(dir, id string) (domain.AITaskDetail, error) {
	var detail domain.AITaskDetail
	f, err := os.Open(tracePath(dir, id))
	if err != nil {
		return detail, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16<<20+1))
	if err != nil {
		return detail, err
	}
	if len(data) > 16<<20 {
		return detail, errors.New("任务详情文件过大")
	}
	if err = json.Unmarshal(data, &detail); err != nil {
		return detail, err
	}
	if detail.TaskID != id || len(detail.Events) > traceEventCount {
		return domain.AITaskDetail{}, errors.New("任务详情无效")
	}
	return detail, nil
}

func removeTaskDetail(dir, id string) error {
	err := os.Remove(tracePath(dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func pruneTaskDetails(dir string, tasks []domain.AITask) error {
	entries, err := os.ReadDir(filepath.Join(dir, "traces"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	keep := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		keep[filepath.Base(tracePath(dir, task.ID))] = true
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || keep[entry.Name()] {
			continue
		}
		if err := os.Remove(filepath.Join(dir, "traces", entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
