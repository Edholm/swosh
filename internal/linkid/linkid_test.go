package linkid

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEnglish(t *testing.T) {
	testIDs(t, English, func(adj, noun string) bool {
		return slices.Contains(englishAdjectives, adj) && slices.Contains(englishNouns, noun)
	})
}

// TestSwedish also checks that adjectives agree with their nouns.
func TestSwedish(t *testing.T) {
	var en, ett int
	testIDs(t, Swedish, func(adj, noun string) bool {
		if slices.Contains(swedishEttNouns, noun) {
			ett++
			return slices.ContainsFunc(swedishAdjectives, func(a adjective) bool { return a.ett == adj })
		}
		en++
		return slices.Contains(swedishEnNouns, noun) &&
			slices.ContainsFunc(swedishAdjectives, func(a adjective) bool { return a.en == adj })
	})
	if en == 0 || ett == 0 {
		t.Errorf("got %d en words and %d ett words, want some of both", en, ett)
	}
}

func testIDs(t *testing.T, newID func() string, valid func(adj, noun string) bool) {
	t.Helper()
	seen := map[string]bool{}
	for range 1000 {
		id := newID()
		adj, noun, _ := strings.Cut(id, "-")
		if !valid(adj, noun) {
			t.Fatalf("got %q, want adjective-noun", id)
		}
		seen[id] = true
	}
	// About 2 repeats are expected.
	if len(seen) < 980 {
		t.Errorf("1000 ids had only %d distinct values", len(seen))
	}
}

// TestWords keeps the lists easy to maintain and the ids easy to read.
func TestWords(t *testing.T) {
	var enForms, ettForms []string
	for _, a := range swedishAdjectives {
		enForms = append(enForms, a.en)
		ettForms = append(ettForms, a.ett)
	}
	if !slices.IsSortedFunc(swedishAdjectives, func(a, b adjective) int { return cmp.Compare(a.en, b.en) }) {
		t.Error("swedishAdjectives are not sorted")
	}
	for _, l := range []struct {
		name       string
		adjectives []string
		nouns      [][]string
	}{
		{"English", englishAdjectives, [][]string{englishNouns}},
		{"Swedish en", enForms, [][]string{swedishEnNouns, swedishEttNouns}},
		{"Swedish ett", ettForms, [][]string{swedishEnNouns, swedishEttNouns}},
	} {
		t.Run(l.name, func(t *testing.T) {
			seen := map[string]bool{}
			nouns := 0
			for _, words := range l.nouns {
				nouns += len(words)
				if !slices.IsSorted(words) {
					t.Errorf("the nouns from %q are not sorted", words[0])
				}
			}
			for _, w := range slices.Concat(append(l.nouns, l.adjectives)...) {
				if !validWord.MatchString(w) {
					t.Errorf("%q is not 3 to 9 letters a-z", w)
				}
				if seen[w] {
					t.Errorf("%q is listed twice", w)
				}
				seen[w] = true
			}
			// Fewer ids would make collisions, and guessing links, more likely.
			if n := len(l.adjectives) * nouns; n < 200_000 {
				t.Errorf("the lists give %d ids, want at least 200000", n)
			}
		})
	}
}

var validWord = regexp.MustCompile(`^[a-z]{3,9}$`)
