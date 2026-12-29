// Package linkid makes the ids of new links. They are one or more adjectives and
// a noun, like "brave-otter" or "glad-modig-utter", so that people can read them
// out and type them without mixing up characters.
package linkid

import (
	"crypto/rand"
	"math/big"
	"slices"
	"strings"
)

// English returns the given number of random English adjectives, all different,
// and a noun, joined by hyphens.
//
// With one adjective each language has a few hundred thousand ids, so the caller
// must retry when a link is taken. So few can be guessed, which internal/web
// limits. Every further adjective gives hundreds of times more.
func English(adjectives int) string {
	words := pickDistinct(englishAdjectives, adjectives)
	return strings.Join(append(words, pick(englishNouns)), "-")
}

// Swedish is like English, with Swedish words that have no å, ä or ö. The
// adjectives agree with the noun: "glad-utter" but "glatt-lejon".
func Swedish(adjectives int) string {
	// Every id is equally likely, whichever list its noun is in.
	i := randN(len(swedishEnNouns) + len(swedishEttNouns))
	ett := i >= len(swedishEnNouns)
	var words []string
	for _, a := range pickDistinct(swedishAdjectives, adjectives) {
		if ett {
			words = append(words, a.ett)
		} else {
			words = append(words, a.en)
		}
	}
	if ett {
		words = append(words, swedishEttNouns[i-len(swedishEnNouns)])
	} else {
		words = append(words, swedishEnNouns[i])
	}
	return strings.Join(words, "-")
}

// pickDistinct returns n different random words. n must be far below len(words).
func pickDistinct[T comparable](words []T, n int) []T {
	var picked []T
	for len(picked) < n {
		if w := pick(words); !slices.Contains(picked, w) {
			picked = append(picked, w)
		}
	}
	return picked
}

func pick[T any](words []T) T {
	return words[randN(len(words))]
}

// randN returns a random number from 0 up to but not including n.
func randN(n int) int {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(n))) // never fails
	return int(i.Int64())
}
