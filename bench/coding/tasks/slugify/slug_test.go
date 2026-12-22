package slug

import "testing"

func TestSlugify(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"Hello World", "hello-world"},
		{"  Leading and trailing  ", "leading-and-trailing"},
		{"Go 1.22 -- Release!!", "go-1-22-release"},
		{"Über Größe", "ueber-groesse"},
		{"already-a-slug", "already-a-slug"},
		{"!!!", ""},
		{"a__b", "a-b"},
	} {
		if got := Slugify(c.in); got != c.want {
			t.Errorf("Slugify(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
