package workflow

import "testing"

// The hash is what stored definitions already carry, so it must stay plain
// hex SHA-256 of the code bytes: a change would make every stored code_hash
// disagree with the diagram's meta.
func TestCodeHashIsHexSHA256OfTheCode(t *testing.T) {
	if got, want := CodeHash("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Fatalf("CodeHash(abc) = %s, want %s", got, want)
	}
}
