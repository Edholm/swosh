// Package linkid makes the ids of new links. They are two words, like
// "brave-otter" or "modig-utter", so that people can read them out and type
// them without mixing up characters.
package linkid

import (
	"crypto/rand"
	"math/big"
)

// English returns a random English adjective and noun joined by a hyphen.
//
// Each language has a few hundred thousand ids, so the caller must retry when a
// link is taken. So few can be guessed, which internal/web limits.
func English() string {
	return pick(englishAdjectives) + "-" + pick(englishNouns)
}

// Swedish is like English, with Swedish words that have no å, ä or ö. The
// adjective agrees with the noun: "glad-utter" but "glatt-lejon".
func Swedish() string {
	a := pick(swedishAdjectives)
	// Every id is equally likely, whichever list its noun is in.
	i := randN(len(swedishEnNouns) + len(swedishEttNouns))
	if i < len(swedishEnNouns) {
		return a.en + "-" + swedishEnNouns[i]
	}
	return a.ett + "-" + swedishEttNouns[i-len(swedishEnNouns)]
}

func pick[T any](words []T) T {
	return words[randN(len(words))]
}

// randN returns a random number from 0 up to but not including n.
func randN(n int) int {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(n))) // never fails
	return int(i.Int64())
}
