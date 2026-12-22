package defaults

import (
	"testing"
	"testing/fstest"
)

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// overlayOf makes an overlay holding a foreman.md in each named version.
func overlayOf(texts map[string]string) fstest.MapFS {
	m := fstest.MapFS{}
	for ver, text := range texts {
		m["versions/"+ver+"/foreman.md"] = &fstest.MapFile{Data: []byte(text)}
	}
	return m
}

// TestVersionsOrderNumeric: versions order by number, not text, so 1.10.0
// follows 1.9.0; 1.14.0, the newest, is listed last.
func TestVersionsOrderNumeric(t *testing.T) {
	t.Cleanup(SetArchiveOverlay(overlayOf(map[string]string{"1.10.0": "ten"})))
	vs, err := Versions()
	if err != nil {
		t.Fatal(err)
	}
	i2, i9, i10 := indexOf(vs, "1.2.0"), indexOf(vs, "1.9.0"), indexOf(vs, "1.10.0")
	if i2 < 0 || i9 < 0 || i10 < 0 || !(i2 < i9 && i9 < i10) {
		t.Fatalf("want 1.2.0 < 1.9.0 < 1.10.0, got %v", vs)
	}
	if vs[len(vs)-1] != "1.14.0" {
		t.Errorf("1.14.0 not last: %v", vs)
	}
}

// TestVersionsOddNames: a name that is not a dotted number sorts before
// every numbered version and never panics.
func TestVersionsOddNames(t *testing.T) {
	t.Cleanup(SetArchiveOverlay(overlayOf(map[string]string{
		"zeta": "z", "alpha": "a", "9.x": "x", "1.99999999999999999999999.0": "big",
	})))
	vs, err := Versions()
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, odd := range []string{"1.99999999999999999999999.0", "9.x", "alpha", "zeta"} {
		i := indexOf(vs, odd)
		if i < 0 || i <= last {
			t.Fatalf("%q misplaced in %v", odd, vs)
		}
		last = i
	}
	if i := indexOf(vs, "1.0.0"); i < last {
		t.Errorf("1.0.0 listed before an odd name: %v", vs)
	}
}

// TestFindByDigestNewestNumeric: two versions with the same text, 1.9.0 and
// 1.10.0; the newest by number wins.
func TestFindByDigestNewestNumeric(t *testing.T) {
	old, err := ArchiveText("1.9.0", "foreman.md")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetArchiveOverlay(overlayOf(map[string]string{"1.10.0": old})))
	_, ver, ok := FindByDigest("foreman.md", Digest(old))
	if !ok || ver != "1.10.0" {
		t.Errorf("FindByDigest = %q, %v; want 1.10.0", ver, ok)
	}
}
