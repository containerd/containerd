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
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"
)

type trackKey struct{}

func WithTrack(ctx context.Context, track string) context.Context {
	return context.WithValue(ctx, trackKey{}, track)
}

func trackFrom(ctx context.Context) string {
	if track, ok := ctx.Value(trackKey{}).(string); ok && track != "" {
		return track
	}
	return "default"
}

type Event struct {
	Track  string            `json:"track"`
	Kind   string            `json:"kind"`
	Name   string            `json:"name"`
	Start  time.Time         `json:"start"`
	End    time.Time         `json:"end"`
	DurMS  float64           `json:"dur_ms"`
	Fields map[string]string `json:"fields,omitempty"`
	Error  string            `json:"error,omitempty"`
}

type Recorder struct {
	mu   sync.Mutex
	file *os.File
	enc  *json.Encoder
}

func New(jsonlPath string) (*Recorder, error) {
	f, err := os.Create(jsonlPath)
	if err != nil {
		return nil, err
	}
	return &Recorder{file: f, enc: json.NewEncoder(f)}, nil
}

func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file, r.enc = nil, nil
	return err
}

func (r *Recorder) Start(ctx context.Context, kind, name string) *Span {
	return &Span{
		rec: r,
		ev: Event{
			Track: trackFrom(ctx),
			Kind:  kind,
			Name:  name,
			Start: time.Now(),
		},
	}
}

type Span struct {
	rec *Recorder
	ev  Event
}

func (s *Span) Set(key, val string) {
	if val == "" {
		return
	}
	if s.ev.Fields == nil {
		s.ev.Fields = map[string]string{}
	}
	s.ev.Fields[key] = val
}

func (s *Span) End(err error) {
	s.ev.End = time.Now()
	s.ev.DurMS = float64(s.ev.End.Sub(s.ev.Start).Microseconds()) / 1000.0
	if err != nil {
		s.ev.Error = err.Error()
	}
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if s.rec.enc != nil {
		_ = s.rec.enc.Encode(s.ev)
	}
}
