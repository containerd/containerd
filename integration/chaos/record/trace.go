/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package record

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"time"
)

type traceFile struct {
	DisplayTimeUnit string       `json:"displayTimeUnit"`
	TraceEvents     []traceEvent `json:"traceEvents"`
}

// Chrome Trace Event Format:
// https://docs.google.com/document/d/1CvAClvFfyA5R-PhYUmn5OOQtYMH4h6I0nSsKchNAySU/preview
type traceEvent struct {
	Name  string         `json:"name"`
	Cat   string         `json:"cat,omitempty"`
	Ph    string         `json:"ph"`
	TS    int64          `json:"ts,omitempty"`
	Dur   int64          `json:"dur,omitempty"`
	PID   int            `json:"pid"`
	TID   int            `json:"tid"`
	CName string         `json:"cname,omitempty"`
	Args  map[string]any `json:"args,omitempty"`
}

// ConvertTrace converts a recorded events JSONL file into Chrome Trace Event
// Format for Perfetto UI (https://ui.perfetto.dev).
func ConvertTrace(jsonlPath, tracePath string) error {
	events, err := readEvents(jsonlPath)
	if err != nil {
		return err
	}
	f, err := os.Create(tracePath)
	if err != nil {
		return err
	}
	bw := bufio.NewWriter(f)
	return errors.Join(json.NewEncoder(bw).Encode(buildTrace(events)), bw.Flush(), f.Close())
}

func readEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var events []Event
	dec := json.NewDecoder(bufio.NewReader(f))
	for {
		var ev Event
		if err := dec.Decode(&ev); errors.Is(err, io.EOF) {
			return events, nil
		} else if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
}

func buildTrace(events []Event) traceFile {
	out := traceFile{DisplayTimeUnit: "ms"}
	if len(events) == 0 {
		return out
	}

	origin := events[0].Start
	tids := map[string]int{}
	for _, ev := range events {
		if ev.Start.Before(origin) {
			origin = ev.Start
		}
		tids[ev.Track] = 0
	}

	out.TraceEvents = []traceEvent{
		{Name: "process_name", Ph: "M", PID: 1, Args: map[string]any{"name": "chaos"}},
	}
	for i, track := range slices.Sorted(maps.Keys(tids)) {
		tids[track] = i + 1
		out.TraceEvents = append(out.TraceEvents,
			traceEvent{Name: "thread_name", Ph: "M", PID: 1, TID: i + 1, Args: map[string]any{"name": track}},
			traceEvent{Name: "thread_sort_index", Ph: "M", PID: 1, TID: i + 1, Args: map[string]any{"sort_index": i + 1}},
		)
	}
	for _, ev := range events {
		out.TraceEvents = append(out.TraceEvents, traceEvent{
			Name:  ev.Name,
			Cat:   ev.Kind,
			Ph:    "X",
			TS:    max(ev.Start.Sub(origin).Microseconds(), 0),
			Dur:   max(ev.End.Sub(ev.Start).Microseconds(), 1),
			PID:   1,
			TID:   tids[ev.Track],
			CName: eventColor(ev),
			Args:  eventArgs(ev),
		})
	}
	return out
}

func eventArgs(ev Event) map[string]any {
	args := map[string]any{
		"start": ev.Start.Format(time.RFC3339Nano),
		"end":   ev.End.Format(time.RFC3339Nano),
	}
	for k, v := range ev.Fields {
		args[k] = v
	}
	if ev.Error != "" {
		args["error"] = ev.Error
	}
	return args
}

func eventColor(ev Event) string {
	switch {
	case ev.Error != "":
		return "terrible"
	case ev.Kind == "fault":
		return "olive"
	default:
		return ""
	}
}
