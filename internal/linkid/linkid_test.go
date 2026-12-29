package linkid

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestEnglish(t *testing.T) {
	testIDs(t, English, func(adjs []string, noun string) bool {
		return slices.Contains(englishNouns, noun) &&
			!slices.ContainsFunc(adjs, func(adj string) bool { return !slices.Contains(englishAdjectives, adj) })
	})
}

// TestSwedish also checks that adjectives agree with their nouns.
func TestSwedish(t *testing.T) {
	var enForms, ettForms []string
	for _, a := range swedishAdjectives {
		enForms = append(enForms, a.en)
		ettForms = append(ettForms, a.ett)
	}
	var en, ett int
	testIDs(t, Swedish, func(adjs []string, noun string) bool {
		forms := enForms
		switch {
		case slices.Contains(swedishEnNouns, noun):
			en++
		case slices.Contains(swedishEttNouns, noun):
			ett++
			forms = ettForms
		default:
			return false
		}
		return !slices.ContainsFunc(adjs, func(adj string) bool { return !slices.Contains(forms, adj) })
	})
	if en == 0 || ett == 0 {
		t.Errorf("got %d en words and %d ett words, want some of both", en, ett)
	}
}

func testIDs(t *testing.T, newID func(adjectives int) string, valid func(adjs []string, noun string) bool) {
	t.Helper()
	for _, adjectives := range []int{1, 2} {
		seen := map[string]bool{}
		for range 1000 {
			id := newID(adjectives)
			words := strings.Split(id, "-")
			adjs, noun := words[:len(words)-1], words[len(words)-1]
			if len(adjs) != adjectives || !valid(adjs, noun) {
				t.Fatalf("got %q, want %d adjectives and a noun", id, adjectives)
			}
			if adjectives == 2 && adjs[0] == adjs[1] {
				t.Fatalf("got %q, which repeats an adjective", id)
			}
			seen[id] = true
		}
		// About 2 repeats are expected with one adjective.
		if len(seen) < 980 {
			t.Errorf("1000 ids with %d adjectives had only %d distinct values", adjectives, len(seen))
		}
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
