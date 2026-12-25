// Package names says which box names are allowed and makes them, like quiet-fox.
package names

import (
	"math/rand/v2"
	"regexp"
	"strconv"
)

var adjectives = []string{
	"quiet", "brave", "swift", "calm", "bold", "bright", "clever", "eager", "gentle", "happy",
	"keen", "lively", "lucky", "merry", "nimble", "proud", "quick", "sharp", "steady", "sunny",
	"tidy", "warm", "wise", "zesty", "amber", "azure", "coral", "crimson", "golden", "ivory",
	"jade", "misty", "rosy", "silver", "velvet", "frosty", "breezy", "dusky", "plucky", "spry",
}

var nouns = []string{
	"fox", "owl", "hare", "otter", "lynx", "wren", "finch", "badger", "heron", "robin",
	"marten", "stoat", "vole", "newt", "moth", "crane", "falcon", "raven", "bison", "panda",
	"koala", "lemur", "gecko", "ibis", "kite", "mole", "puffin", "quail", "seal", "tern",
	"yak", "zebra", "beetle", "dingo", "egret", "ferret", "gopher", "hedgehog", "jackal", "magpie",
}

// New returns a name not in taken.
func New(taken map[string]bool) string {
	for i := 0; ; i++ {
		n := adjectives[rand.IntN(len(adjectives))] + "-" + nouns[rand.IntN(len(nouns))]
		if i >= 100 {
			n += "-" + strconv.Itoa(rand.IntN(1000))
		}
		if !taken[n] {
			return n
		}
	}
}

// Max is the longest name a box may have: a hostname label's length.
const Max = 63

var valid = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Valid says name may name a box.
func Valid(name string) bool { return valid.MatchString(name) }

// Fit is base followed by suffix, base cut so that the whole has at most max
// bytes: how Hutch names one thing after another.
func Fit(base, suffix string, max int) string {
	return base[:min(len(base), max-len(suffix))] + suffix
}
