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

package fsview

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"
	"text/template"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/errdefs"
)

// View is an interface for temporarily viewing a filesystem,
// implementing the fs.FS interface with a close method.
type View interface {
	fs.FS
	Close() error
}

type view struct {
	fs.FS
	cleanup func() error
}

func (v view) Close() error {
	if v.cleanup != nil {
		return v.cleanup()
	}
	return nil
}

// readLinkView wraps an fs.ReadLinkFS with a cleanup function,
// implementing both View and fs.ReadLinkFS.
type readLinkView struct {
	fs.ReadLinkFS
	cleanup func() error
}

func (v readLinkView) Close() error {
	if v.cleanup != nil {
		return v.cleanup()
	}
	return nil
}

// newView creates a View that preserves fs.ReadLinkFS if the underlying
// fs.FS implements it.
func newView(fsys fs.FS, cleanup func() error) View {
	if rl, ok := fsys.(fs.ReadLinkFS); ok {
		return readLinkView{ReadLinkFS: rl, cleanup: cleanup}
	}
	return view{FS: fsys, cleanup: cleanup}
}

// FSMounts returns a View for the provided mounts if possible to open
// the mounts directly without mounting.
//
// If not supported, a nil View and an error will be returned. The error is
// ErrNotImplemented only if the caller can use a read-only mount instead.
func FSMounts(m []mount.Mount) (View, error) {
	if len(m) == 0 {
		return nil, nil
	}
	v, err := resolveMount(m[len(m)-1], m[:len(m)-1])
	if errors.Is(err, errdefs.ErrNotImplemented) {
		// The caller falls back to a read-only mount of m.
		if o := unconvertibleOption(m); o != "" {
			return nil, fmt.Errorf("overlay option %q cannot be safely converted for a read-only mount", o)
		}
	}
	return v, err
}

// resolveMount tries registered handlers first, then built-in handlers.
func resolveMount(m mount.Mount, preceding []mount.Mount) (View, error) {
	for _, h := range registered {
		if h.HandleMount == nil {
			continue
		}
		v, err := h.HandleMount(m)
		if errors.Is(err, errdefs.ErrNotImplemented) {
			continue
		}
		return v, err
	}

	switch {
	case m.Type == "bind" || m.Type == "rbind":
		return openBind(m)
	case m.Type == "overlay":
		return openOverlay(m)
	case strings.HasPrefix(m.Type, "format/"):
		return openFormatMount(m, preceding)
	}

	return nil, fmt.Errorf("mount type %s cannot be directly viewed: %w", m.Type, errdefs.ErrNotImplemented)
}

func openBind(m mount.Mount) (View, error) {
	r, err := os.OpenRoot(m.Source)
	if err != nil {
		return nil, err
	}
	return newView(r.FS(), r.Close), nil
}

func openOverlay(m mount.Mount) (View, error) {
	if err := checkOverlayOptions(m.Options); err != nil {
		return nil, err
	}
	layers, err := openOverlayPaths(m.Options)
	if err != nil {
		return nil, err
	}
	return newOverlayView(layers)
}

// errOverlayOption reports an overlay option the view cannot handle. Unlike
// an upper of a type that cannot be viewed, such an upper is not left out.
var errOverlayOption = fmt.Errorf("%w", errdefs.ErrNotImplemented)

// checkOverlayOptions returns ErrNotImplemented for options the view cannot handle.
func checkOverlayOptions(options []string) error {
	for _, o := range options {
		var unsupported bool
		if runtime.GOOS == "linux" && strings.ContainsAny(o, ",\\") && !strings.HasPrefix(o, "uidmap=") && !strings.HasPrefix(o, "gidmap=") {
			// The view does not parse comma-joined options or backslash escapes,
			// which are the Linux kernel's mount-option syntax.
			// uidmap/gidmap entries are ignored; their commas separate ID ranges.
			unsupported = true
		} else if val, ok := strings.CutPrefix(o, "lowerdir="); ok {
			// Data-only lower layers require metacopy support.
			unsupported = strings.Contains(val, "::")
		} else if strings.HasPrefix(o, "lowerdir+=") || strings.HasPrefix(o, "datadir+=") {
			// The view does not parse appended layers.
			unsupported = true
		} else if val, ok := strings.CutPrefix(o, "metacopy="); ok {
			// The view reads file data directly from each layer.
			unsupported = val != "off"
		} else if val, ok := strings.CutPrefix(o, "verity="); ok {
			// Verity enables metacopy.
			unsupported = val != "off"
		} else if val, ok := strings.CutPrefix(o, "redirect_dir="); ok {
			// Even "off" follows existing redirects by default.
			unsupported = val != "nofollow"
		}
		if unsupported {
			return fmt.Errorf("overlay option %q cannot be directly viewed: %w", o, errOverlayOption)
		}
	}
	return nil
}

// unconvertibleOption returns an overlay option that read-only conversion may
// misread, or "" if there is none.
func unconvertibleOption(mounts []mount.Mount) string {
	for _, m := range mounts {
		// "format/overlay", "mkdir/overlay" and the like become overlay mounts.
		if m.Type != "overlay" && !strings.HasSuffix(m.Type, "/overlay") {
			continue
		}
		hasUpper := slices.ContainsFunc(m.Options, func(o string) bool {
			return strings.HasPrefix(o, "upperdir=")
		})
		for _, o := range m.Options {
			if !convertsToReadonly(o, hasUpper) {
				return o
			}
		}
	}
	return ""
}

// convertsToReadonly reports whether read-only conversion can handle o.
// The conversion matches whole entries by prefix and moves upperdir to the
// front of lowerdir without escaping it.
func convertsToReadonly(o string, hasUpper bool) bool {
	if hasUpper && strings.HasPrefix(o, "lowerdir+=") {
		return false
	}
	if runtime.GOOS != "linux" {
		return true
	}
	if val, ok := strings.CutPrefix(o, "upperdir="); ok && strings.ContainsAny(val, ":\\") {
		return false
	}
	if n := len(o) - len(strings.TrimRight(o, "\\")); n%2 == 1 {
		// An unescaped trailing backslash escapes the comma before the next entry.
		return false
	}
	parts := splitUnescaped(o, ',')
	if len(parts) == 1 {
		return true
	}
	for _, p := range parts {
		for _, key := range []string{"lowerdir=", "lowerdir+=", "upperdir=", "workdir="} {
			if strings.HasPrefix(p, key) {
				return false
			}
		}
	}
	return true
}

// splitUnescaped splits s on each sep that is not escaped by a backslash.
func splitUnescaped(s string, sep byte) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++ // skip the escaped character
		case sep:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

func openFormatMount(m mount.Mount, preceding []mount.Mount) (View, error) {
	types := strings.Split(m.Type, "/")
	if len(types) < 2 || types[0] != "format" || types[len(types)-1] != "overlay" {
		return nil, errdefs.ErrNotImplemented
	}
	if err := checkOverlayOptions(m.Options); err != nil {
		return nil, err
	}

	var layers []View
	closeLayers := func() {
		for _, l := range layers {
			l.Close()
		}
	}
	for _, opt := range m.Options {
		if val, ok := strings.CutPrefix(opt, "upperdir="); ok {
			upper, err := resolveOverlayValue(val, preceding)
			if err != nil {
				if errors.Is(err, errdefs.ErrNotImplemented) && !errors.Is(err, errOverlayOption) {
					continue
				}
				closeLayers()
				return nil, fmt.Errorf("failed to handle upperdir option: %w", err)
			}
			if len(layers) > 0 {
				layers = append(upper, layers...)
			} else {
				layers = upper
			}
		}
		if val, ok := strings.CutPrefix(opt, "lowerdir="); ok {
			for l := range strings.SplitSeq(val, ":") {
				lowers, err := resolveOverlayValue(l, preceding)
				if err != nil {
					closeLayers()
					return nil, fmt.Errorf("failed to handle lowerdir option: %w", err)
				}
				layers = append(layers, lowers...)
			}
		}
	}

	return newOverlayView(layers)
}

func newOverlayView(layers []View) (View, error) {
	var fsList []fs.FS
	for _, layer := range layers {
		fsList = append(fsList, layer)
	}

	ofs, err := NewOverlayFS(fsList)
	if err != nil {
		for _, layer := range layers {
			layer.Close()
		}
		return nil, err
	}

	return newView(ofs, func() error {
		var errs []error
		for _, layer := range layers {
			errs = append(errs, layer.Close())
		}
		return errors.Join(errs...)
	}), nil
}

// resolveOverlayValue resolves a single overlay option value, which may be
// a plain directory path or a Go template expression like "{{ mount 0 }}".
func resolveOverlayValue(s string, preceding []mount.Mount) ([]View, error) {
	if !strings.Contains(s, "{{") {
		r, err := os.OpenRoot(s)
		if err != nil {
			return nil, err
		}
		return []View{newView(r.FS(), r.Close)}, nil
	}

	tmplExpr, suffix := splitTemplateSuffix(s)

	var layers []View
	addLayer := func(v View) { layers = append(layers, v) }
	boundsCheck := func(i int) error {
		if i < 0 || i >= len(preceding) {
			return fmt.Errorf("index out of bounds: %d, has %d preceding mounts", i, len(preceding))
		}
		return nil
	}

	fm := template.FuncMap{
		"source": func(i int) (string, error) {
			if err := boundsCheck(i); err != nil {
				return "", err
			}
			r, err := os.OpenRoot(preceding[i].Source)
			if err != nil {
				return "", fmt.Errorf("failed to open source of mount %d: %w", i, err)
			}
			addLayer(newView(r.FS(), r.Close))
			return "", nil
		},
		"mount": func(i int) (string, error) {
			if err := boundsCheck(i); err != nil {
				return "", err
			}
			v, err := resolveMount(preceding[i], preceding[:i])
			if err != nil {
				return "", fmt.Errorf("failed to resolve mount %d: %w", i, err)
			}
			addLayer(v)
			return "", nil
		},
		"overlay": func(start, end int) (string, error) {
			i := start
			for {
				if err := boundsCheck(i); err != nil {
					return "", err
				}
				v, err := resolveMount(preceding[i], preceding[:i])
				if err != nil {
					return "", fmt.Errorf("failed to resolve mount %d: %w", i, err)
				}
				addLayer(v)
				if i == end {
					break
				}
				if start > end {
					i--
				} else {
					i++
				}
			}
			return "", nil
		},
	}

	t, err := template.New("").Funcs(fm).Parse(tmplExpr)
	if err != nil {
		return nil, err
	}

	if err := t.Execute(io.Discard, nil); err != nil {
		for _, l := range layers {
			l.Close()
		}
		return nil, err
	}

	if suffix != "" {
		for i, l := range layers {
			subFS, err := fs.Sub(l, suffix)
			if err != nil {
				for _, l := range layers {
					l.Close()
				}
				return nil, fmt.Errorf("failed to create sub view for path %q: %w", suffix, err)
			}
			layers[i] = newView(subFS, l.Close)
		}
	}

	return layers, nil
}

func splitTemplateSuffix(s string) (string, string) {
	i := strings.LastIndex(s, "}}")
	if i < 0 {
		return s, ""
	}
	tmpl := s[:i+2]
	suffix := strings.TrimPrefix(s[i+2:], "/")
	return tmpl, suffix
}

func openOverlayPaths(options []string) ([]View, error) {
	var (
		lower string
		paths []string
	)
	for _, o := range options {
		if val, ok := strings.CutPrefix(o, "lowerdir="); ok {
			lower = val
		} else if val, ok := strings.CutPrefix(o, "upperdir="); ok {
			paths = append(paths, val)
		}
	}
	if lower != "" {
		paths = append(paths, strings.Split(lower, ":")...)
	}

	var layers []View
	for _, p := range paths {
		r, err := os.OpenRoot(p)
		if err != nil {
			for _, l := range layers {
				l.Close()
			}
			return nil, err
		}
		layers = append(layers, newView(r.FS(), r.Close))
	}
	return layers, nil
}
