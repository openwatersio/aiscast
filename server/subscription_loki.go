package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

type subscriptionLoki struct {
	client *http.Client
	url    string
}

type subscriptionStream struct {
	Labels map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

// One event can expand to thousands of target rows.
const subscriptionRowsPerPush = 256

type subscriptionLabels struct {
	kind, protocol, segment, plan string
}

func (l *subscriptionLoki) write(ctx context.Context, events ...subscriptionEvent) error {
	var batch struct {
		Streams []*subscriptionStream `json:"streams"`
	}
	streams := make(map[subscriptionLabels]*subscriptionStream)
	count := 0
	flush := func() error {
		if count == 0 {
			return nil
		}
		data, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.url, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		r, err := l.client.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusNoContent {
			return fmt.Errorf("subscription telemetry push: HTTP %d", r.StatusCode)
		}
		clear(streams)
		batch.Streams = batch.Streams[:0]
		count = 0
		return nil
	}
	for _, e := range events {
		t := strconv.FormatInt(e.T.UnixNano(), 10)
		err := e.writeRows(func(row subscriptionRow) error {
			labels := subscriptionLabels{row.Kind, e.Protocol, e.Segment, e.Plan}
			stream := streams[labels]
			if stream == nil {
				stream = &subscriptionStream{Labels: map[string]string{
					"job": "aiscast-subscriptions", "kind": labels.kind,
				}}
				if !e.heartbeat {
					stream.Labels["protocol"] = labels.protocol
					stream.Labels["segment"] = labels.segment
					stream.Labels["plan"] = labels.plan
				}
				streams[labels] = stream
				batch.Streams = append(batch.Streams, stream)
			}
			data, err := json.Marshal(row)
			if err != nil {
				return err
			}
			stream.Values = append(stream.Values, [2]string{t, string(data)})
			count++
			if count == subscriptionRowsPerPush {
				return flush()
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return flush()
}
