package process

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	tetragon "github.com/cilium/tetragon/api/v1/tetragon"
	"google.golang.org/protobuf/encoding/protojson"
)

// Replay applies a finite NDJSON or array dump without a live subscription.
// "-" reads the output of tetra getevents from standard input.
func Replay(ctx context.Context, path string, builder *Builder) (Stats, error) {
	var stats Stats
	records, err := readEvents(path)
	if err != nil {
		return stats, err
	}
	for i, record := range records {
		select {
		case <-ctx.Done():
			return stats, nil
		default:
		}
		event, err := decodeEvent(record)
		if err != nil {
			return stats, fmt.Errorf("event %d: %w", i+1, err)
		}
		stats.apply(builder, event)
	}
	return stats, nil
}

func readEvents(path string) ([]json.RawMessage, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	return splitEvents(data)
}

func decodeEvent(record json.RawMessage) (*tetragon.GetEventsResponse, error) {
	var event tetragon.GetEventsResponse
	options := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := options.Unmarshal(record, &event); err != nil {
		return nil, err
	}
	return &event, nil
}

func splitEvents(data []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var array []json.RawMessage
		if err := json.Unmarshal(trimmed, &array); err != nil {
			return nil, fmt.Errorf("parse event array: %w", err)
		}
		return array, nil
	}
	records := []json.RawMessage{}
	for _, line := range bytes.Split(trimmed, []byte{'\n'}) {
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		records = append(records, json.RawMessage(line))
	}
	return records, nil
}
