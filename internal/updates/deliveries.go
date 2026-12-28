package updates

import (
	"fmt"
	"maps"
	"path/filepath"
	"sort"

	"project-alpha/internal/updater"
)

type deliveryStore struct {
	directory string
	journal   updater.DeliveryJournal
}

func (m *deliveryStore) commit(s updater.DeliveryJournal) error {
	if err := updater.WriteJSON(filepath.Join(m.directory, "update-deliveries.json"), s); err != nil {
		return err
	}
	m.journal = s
	return nil
}

// queue persists each worker's obligation before control acknowledges
// registry. Retain the newest publication per channel, including receipts, so
// duplicate/reordered messages do not requeue acknowledged work. Keeping stable
// and prerelease separately lets workers choose their own channel.
func (m *deliveryStore) queue(repo string, r Release, ids []string) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.Repo != repo {
		return fmt.Errorf("release repository differs from update settings")
	}
	s := updater.DeliveryJournal{Format: 1, Nodes: make(map[string]map[string]updater.NodeDelivery, len(ids))}
	for _, id := range ids {
		channels := maps.Clone(m.journal.Nodes[id])
		if channels == nil {
			channels = map[string]updater.NodeDelivery{}
		}
		for channel, d := range channels {
			if d.Release.Repo != r.Repo {
				delete(channels, channel)
			}
		}
		channel := r.Channel()
		old, ok := channels[channel]
		if !ok || r.Published.After(old.Release.Published) {
			channels[channel] = updater.NodeDelivery{Release: r}
		}
		s.Nodes[id] = channels
	}
	return m.commit(s)
}

func (m *deliveryStore) pending(repo, id string) []Release {
	var releases []Release
	for _, d := range m.journal.Nodes[id] {
		if !d.Delivered && d.Release.Repo == repo {
			releases = append(releases, d.Release)
		}
	}
	sort.Slice(releases, func(i, j int) bool { return releases[i].Published.Before(releases[j].Published) })
	return releases
}

func (m *deliveryStore) delivered(id string, r Release) error {
	channel := r.Channel()
	d, ok := m.journal.Nodes[id][channel]
	if !ok || d.Release.Delivery != r.Delivery || d.Delivered {
		return nil
	}
	s := m.journal
	s.Nodes = maps.Clone(s.Nodes)
	s.Nodes[id] = maps.Clone(s.Nodes[id])
	d.Delivered = true
	s.Nodes[id][channel] = d
	return m.commit(s)
}

func (m *deliveryStore) pendingCount(repo string) int {
	count := 0
	for _, channels := range m.journal.Nodes {
		for _, d := range channels {
			if !d.Delivered && d.Release.Repo == repo {
				count++
			}
		}
	}
	return count
}
