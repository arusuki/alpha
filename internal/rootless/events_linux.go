package rootless

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type eventWatcher struct {
	cancel context.CancelFunc
	ready  bool // The target endpoint has completed its first reconciliation.
}

type bindingEvent struct {
	host, id string
	source   bool
	watcher  *eventWatcher
}

// Only endpoints with saved bindings need a stream;
// the rootless stream detects socket replacement through connection EOF.
func (d *daemon) syncWatchers() {
	wanted := map[string]bool{}
	if d.ctx.Err() == nil {
		for _, b := range d.journal.store.Bindings {
			wanted[b.Host] = true
		}
		if len(wanted) > 0 && d.journal.manager.service == serviceRootless {
			wanted["unix://"+layout(d.journal.user).Socket] = true
		}
	}
	for host, watcher := range d.watchers {
		if !wanted[host] {
			watcher.cancel()
			delete(d.watchers, host)
		}
	}
	if d.watchers == nil {
		d.watchers = map[string]*eventWatcher{}
	}
	for host := range wanted {
		if d.watchers[host] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(d.ctx)
		watcher := &eventWatcher{cancel: cancel}
		d.watchers[host] = watcher
		d.wg.Go(func() { d.watchEvents(ctx, host, watcher) })
	}
}

// Subscribe before inspecting current state, so events during reconciliation
// stay buffered in the stream. On reconnect, inspecting current state also
// covers any gap without replaying duplicate historical events.
func (d *daemon) watchEvents(ctx context.Context, host string, watcher *eventWatcher) {
	socket := strings.TrimPrefix(host, "unix://")
	transport := unixTransport(socket)
	if d.journal.manager.service == serviceDRAM {
		transport = d.journal.manager.dramTransport(socket)
	}
	transport.ResponseHeaderTimeout = 10 * time.Second
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	rootless := host == "unix://"+layout(d.journal.user).Socket
	filters := map[string][]string{"type": {"container"}, "event": {"start", "unpause", "die", "destroy"}}
	if rootless {
		// Only stream lifetime matters here; do not consume workload events.
		filters = map[string][]string{"type": {"daemon"}}
	}
	encoded, _ := json.Marshal(filters)
	endpoint := "http://docker/events?" + url.Values{"filters": {string(encoded)}}.Encode()
	for ctx.Err() == nil {
		err := d.consumeEvents(ctx, client, endpoint, host, rootless, watcher)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Docker 事件连接断开：", host, err)
		}
		// Retry only disconnected streams; no periodic state/health polling.
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (d *daemon) consumeEvents(ctx context.Context, client *http.Client, endpoint, host string, rootless bool, watcher *eventWatcher) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("%s: %s", response.Status, strings.TrimSpace(string(message)))
	}
	if err = d.notify(ctx, bindingEvent{host: host, source: rootless, watcher: watcher}); err != nil {
		return err
	}
	decoder := json.NewDecoder(response.Body)
	for {
		var event struct {
			Action string
			Actor  struct{ ID string }
		}
		if err = decoder.Decode(&event); err != nil {
			return err
		}
		if rootless || event.Actor.ID == "" {
			continue
		}
		switch event.Action {
		case "start", "unpause", "die", "destroy":
			if err = d.notify(ctx, bindingEvent{host: host, id: event.Actor.ID, watcher: watcher}); err != nil {
				return err
			}
		}
	}
}

func (d *daemon) notify(ctx context.Context, event bindingEvent) error {
	select {
	case d.events <- event:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *daemon) recoverEvent(e bindingEvent) error {
	if e.watcher != nil && e.watcher != d.watchers[e.host] {
		return nil // The last binding was removed before the event was processed.
	}
	if !e.source {
		err := d.journal.reconcile(e.host, e.id)
		if e.watcher != nil {
			e.watcher.ready = true
		}
		return err
	}
	source, err := socketIdentity(d.journal.sourceSocket)
	if err != nil {
		return err
	}
	// Target subscriptions own initial recovery. Only retry changed or
	// missing receipts when the source reconnects.
	var affected []*binding
	for i, b := range d.journal.store.Bindings {
		watcher := d.watchers[b.Host]
		if watcher == nil || !watcher.ready {
			continue
		}
		if b.Receipt == nil || b.Receipt.Device != uint64(source.Dev) || b.Receipt.Inode != source.Ino {
			affected = append(affected, &d.journal.store.Bindings[i])
		}
	}
	return d.journal.reconcileBindings(affected)
}
