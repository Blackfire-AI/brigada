package engine

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Blackfire-AI/brigada/internal/caps"
	"github.com/Blackfire-AI/brigada/internal/store"
	"github.com/Blackfire-AI/brigada/internal/testsupport"
)

// TestNewKeepsEveryConfigField walks every exported field of Config by
// reflection, sets each to a distinguishable non-zero value, and asserts
// New kept it in e.cfg. A field New does not copy fails here with no test
// edit: the walk synthesizes a value for any new field and compares it
// against what New stored. Expectations follow New's merge semantics, not
// raw equality — the maps merge into the defaults, Caps is copied
// wholesale, and the round caps are owned by their own subtests so an
// ExactRoundCaps overwrite cannot mask a dropped RoundCaps copy.
func TestNewKeepsEveryConfigField(t *testing.T) {
	st := testsupport.OpenStore(t)
	var cfg Config
	v := reflect.ValueOf(&cfg).Elem()
	typ := v.Type()
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		switch f.Name {
		case "RoundCaps", "ExactRoundCaps":
			// The round-caps subtests own these: setting both on one
			// Config lets the ExactRoundCaps overwrite mask a dropped
			// RoundCaps copy line.
			continue
		case "HardCaps":
			// Only entries with limit > 0 merge into DefaultConfig()'s
			// map; a zero entry keeps the kind's default.
			v.Field(i).Set(reflect.ValueOf(map[Kind]time.Duration{
				KindWork:   11 * time.Minute,
				KindLand:   12 * time.Minute,
				KindReview: 0,
			}))
			continue
		case "ClassCaps":
			// The defaults carry no ClassCaps; only limit > 0 entries
			// merge, and a zero entry adds nothing.
			v.Field(i).Set(reflect.ValueOf(map[Kind]time.Duration{
				KindFix:   13 * time.Minute,
				KindSweep: 14 * time.Minute,
				KindWork:  0,
			}))
			continue
		case "Caps":
			// Copied wholesale including zero: the unset layers stay
			// nil, so a per-field merge that skipped zeros is caught.
			n := 7
			v.Field(i).Set(reflect.ValueOf(caps.Limits{
				Global:     &n,
				Account:    map[string]int{"claude": 3},
				NoHeadroom: true,
			}))
			continue
		}
		setConfigFieldNonZero(t, v.Field(i), f.Name, i)
	}
	e := New(st, cfg)
	t.Cleanup(e.StopReleaseCI)

	got := reflect.ValueOf(e.cfg)
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		g, w := got.Field(i), v.Field(i)
		switch f.Name {
		case "RoundCaps", "ExactRoundCaps":
			continue
		case "HardCaps":
			want := DefaultConfig().HardCaps
			want[KindWork] = 11 * time.Minute
			want[KindLand] = 12 * time.Minute
			if !reflect.DeepEqual(g.Interface(), want) {
				t.Errorf("HardCaps: New kept %v, want the defaults merged with the positive entries %v", g.Interface(), want)
			}
			continue
		case "ClassCaps":
			want := map[Kind]time.Duration{KindFix: 13 * time.Minute, KindSweep: 14 * time.Minute}
			if !reflect.DeepEqual(g.Interface(), want) {
				t.Errorf("ClassCaps: New kept %v, want only the positive entries %v", g.Interface(), want)
			}
			continue
		}
		switch f.Type.Kind() {
		case reflect.Func:
			// Func values compare by pointer identity: the injected
			// MakeFunc stub against whatever New stored. A dropped copy
			// leaves the default (or nil), a different code pointer.
			if g.IsNil() || g.Pointer() != w.Pointer() {
				t.Errorf("%s: New did not keep the injected func", f.Name)
			}
		case reflect.Ptr:
			if g.Pointer() != w.Pointer() {
				t.Errorf("%s: New did not keep the injected pointer", f.Name)
			}
		default:
			if !reflect.DeepEqual(g.Interface(), w.Interface()) {
				t.Errorf("%s: New kept %v, want the configured %v", f.Name, g.Interface(), w.Interface())
			}
		}
	}
}

// setConfigFieldNonZero sets field to a distinguishable non-zero value by
// kind, recursing into structs and maps. seed keeps numeric values apart
// per field. A kind with no synthesis fails, so a new field of an unknown
// shape forces explicit handling rather than passing silently.
func setConfigFieldNonZero(t *testing.T, field reflect.Value, name string, seed int) {
	t.Helper()
	switch field.Kind() {
	case reflect.String:
		field.SetString("cfgnew-" + name)
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		field.SetInt(int64(1000 + seed))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		field.SetUint(uint64(1000 + seed))
	case reflect.Float32, reflect.Float64:
		field.SetFloat(float64(1000 + seed))
	case reflect.Func:
		ft := field.Type()
		field.Set(reflect.MakeFunc(ft, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, ft.NumOut())
			for i := range out {
				out[i] = reflect.Zero(ft.Out(i))
			}
			return out
		}))
	case reflect.Ptr:
		// A fresh pointer to the element's zero value: for *bool that is
		// &false, distinguishable from the default &true and from nil.
		field.Set(reflect.New(field.Type().Elem()))
	case reflect.Struct:
		for i := 0; i < field.NumField(); i++ {
			if field.Type().Field(i).IsExported() {
				setConfigFieldNonZero(t, field.Field(i), name+"."+field.Type().Field(i).Name, seed*100+i)
			}
		}
	case reflect.Map:
		m := reflect.MakeMap(field.Type())
		k := reflect.New(field.Type().Key()).Elem()
		setConfigFieldNonZero(t, k, name+"-key", seed)
		val := reflect.New(field.Type().Elem()).Elem()
		setConfigFieldNonZero(t, val, name+"-val", seed)
		m.SetMapIndex(k, val)
		field.Set(m)
	default:
		t.Fatalf("field %s: no non-zero synthesis for kind %s; add explicit handling", name, field.Kind())
	}
}

// TestNewRoundCaps copies each of the three RoundCaps fields on its own,
// with ExactRoundCaps nil so no overwrite can mask a dropped copy line.
// The values differ from the defaults (2, 2, 3) and from each other, so
// deleting any one of the three copy lines fails.
func TestNewRoundCaps(t *testing.T) {
	st := testsupport.OpenStore(t)
	e := New(st, Config{RoundCaps: RoundCaps{Fix: 11, Review: 12, Restart: 13}})
	t.Cleanup(e.StopReleaseCI)
	if want := (RoundCaps{Fix: 11, Review: 12, Restart: 13}); e.cfg.RoundCaps != want {
		t.Errorf("RoundCaps: New kept %+v, want %+v", e.cfg.RoundCaps, want)
	}
}

// TestNewExactRoundCaps asserts the wholesale replacement: a non-nil
// ExactRoundCaps replaces the round caps as given, zeros included, and
// wins over any RoundCaps set on the same Config.
func TestNewExactRoundCaps(t *testing.T) {
	st := testsupport.OpenStore(t)
	e := New(st, Config{
		RoundCaps:      RoundCaps{Fix: 9, Review: 9, Restart: 9},
		ExactRoundCaps: &RoundCaps{Fix: 0, Review: 5, Restart: 0},
	})
	t.Cleanup(e.StopReleaseCI)
	if want := (RoundCaps{Fix: 0, Review: 5, Restart: 0}); e.cfg.RoundCaps != want {
		t.Errorf("RoundCaps: New kept %+v, want the ExactRoundCaps replacement %+v", e.cfg.RoundCaps, want)
	}
}

// TestNewDataDirStateDirDefaults pins the derived directories: an unset
// DataDir falls back to the store file's directory, StateDir defaults to
// DataDir, and a store with no file of its own keeps both zero.
func TestNewDataDirStateDirDefaults(t *testing.T) {
	st := testsupport.OpenStore(t)
	dir := filepath.Dir(st.Path())
	e := New(st, Config{})
	t.Cleanup(e.StopReleaseCI)
	if e.cfg.DataDir != dir {
		t.Errorf("DataDir: New kept %q, want the store file's directory %q", e.cfg.DataDir, dir)
	}
	if e.cfg.StateDir != dir {
		t.Errorf("StateDir: New kept %q, want DataDir %q", e.cfg.StateDir, dir)
	}

	e2 := New(st, Config{DataDir: "/cfgnew-data"})
	t.Cleanup(e2.StopReleaseCI)
	if e2.cfg.StateDir != "/cfgnew-data" {
		t.Errorf("StateDir: New kept %q, want the set DataDir %q", e2.cfg.StateDir, "/cfgnew-data")
	}

	mem, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open in-memory store: %v", err)
	}
	t.Cleanup(func() { mem.Close() })
	e3 := New(mem, Config{})
	t.Cleanup(e3.StopReleaseCI)
	if e3.cfg.DataDir != "" || e3.cfg.StateDir != "" {
		t.Errorf("a store with no file: DataDir %q, StateDir %q; want both empty", e3.cfg.DataDir, e3.cfg.StateDir)
	}
}
