package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// notifyRepeatAfter is how long the same reason on the same object stays
// quiet, so an event that repeats every few seconds is one message.
const notifyRepeatAfter = 10 * time.Minute

// Notifier is an event recorder that also posts warning events to a webhook
// as {"text": "..."}, the body Slack, Mattermost and Teams workflows accept.
type Notifier struct {
	events.EventRecorder
	URL    string
	Client *http.Client
	Now    func() time.Time

	mu   sync.Mutex
	sent map[string]time.Time
	wg   sync.WaitGroup
}

// NewNotifier wraps the recorder. With an empty URL it returns the recorder unchanged.
func NewNotifier(recorder events.EventRecorder, url string) events.EventRecorder {
	if url == "" {
		return recorder
	}
	return &Notifier{EventRecorder: recorder, URL: url, Client: &http.Client{Timeout: 5 * time.Second}, Now: time.Now}
}

func (n *Notifier) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any) {
	n.EventRecorder.Eventf(regarding, related, eventtype, reason, action, note, args...)
	if eventtype != corev1.EventTypeWarning {
		return
	}
	name := "?"
	if acc, err := meta.Accessor(regarding); err == nil {
		name = acc.GetName()
	}
	key := name + "/" + reason
	now := n.Now()
	n.mu.Lock()
	if n.sent == nil {
		n.sent = map[string]time.Time{}
	}
	last, seen := n.sent[key]
	if seen && now.Sub(last) < notifyRepeatAfter {
		n.mu.Unlock()
		return
	}
	n.sent[key] = now
	for k, at := range n.sent {
		if now.Sub(at) >= notifyRepeatAfter {
			delete(n.sent, k)
		}
	}
	n.mu.Unlock()

	text := fmt.Sprintf("Mekanik: %s on %s: %s", reason, name, fmt.Sprintf(note, args...))
	n.wg.Go(func() { n.post(text) })
}

// post never fails the caller: a webhook that is down must not stop remediation.
func (n *Notifier) post(text string) {
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.Client.Do(req)
	if err != nil {
		logf.Log.WithName("notify").Info("Could not post to the webhook", "error", err.Error())
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		logf.Log.WithName("notify").Info("Webhook refused the message", "status", resp.StatusCode)
	}
}
