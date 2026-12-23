package wallet

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	bip39 "github.com/tyler-smith/go-bip39"
)

// A tracked file goes public with the repository, and gitleaks has no rule for a seed phrase.
func TestNoTrackedFileHoldsAPrivateSeedPhrase(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	listed, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		t.Fatalf("git ls-files, which needs git and a checkout: %v", err)
	}
	read := 0
	for name := range strings.SplitSeq(strings.TrimRight(string(listed), "\x00"), "\x00") {
		// A symlink, a submodule and a file the tree no longer has hold no text of their own.
		if info, err := os.Lstat(filepath.Join(root, name)); err != nil || !info.Mode().IsRegular() {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		read++
		if bytes.IndexByte(body, 0) >= 0 {
			continue
		}
		for _, line := range privateSeedLines(string(body)) {
			t.Errorf("%s:%d holds a BIP-39 seed phrase that is not a public test phrase. Remove it; if it is a real "+
				"seed, treat it as exposed and move its funds. A test takes a public phrase or makes one as it runs",
				name, line)
		}
	}
	if read < 1000 {
		t.Fatalf("read %d tracked files: the list no longer holds the repository", read)
	}
}

func TestAPrivateSeedPhraseIsFoundInAnySpellingOnItsLine(t *testing.T) {
	for _, bits := range []int{128, 160, 192, 224, 256} {
		entropy, err := bip39.NewEntropy(bits)
		if err != nil {
			t.Fatal(err)
		}
		phrase, err := bip39.NewMnemonic(entropy)
		if err != nil {
			t.Fatal(err)
		}
		words := strings.Fields(phrase)
		for spelling, line := range map[string]string{
			"plain":                  phrase,
			"upper case with commas": "SEED: " + strings.ToUpper(strings.Join(words, ", ")) + ".",
			"numbered and quoted":    `"1. ` + strings.Join(words, `", "2. `) + `"`,
			"among other list words": "abandon ability " + phrase + " zone zoo",
		} {
			// The phrase stays out of the message: a failure's log is public too.
			if got := privateSeedLines("first line\n" + line + "\nlast line"); !slices.Equal(got, []int{2}) {
				t.Errorf("a fresh phrase of %d words, %s: found on lines %v, want 2", len(words), spelling, got)
			}
		}
	}
}

func TestAPublicPhraseAndAWrongChecksumAreNoPrivateSeed(t *testing.T) {
	for _, phrase := range publicMnemonics {
		if got := privateSeedLines(strings.ToUpper(strings.ReplaceAll(phrase, " ", ", "))); got != nil {
			t.Errorf("the public phrase %q is reported", phrase)
		}
	}
	const listed = "abandon ability able about above absent absorb abstract absurd abuse access accident account accuse"
	if got := privateSeedLines(listed); got != nil {
		t.Errorf("%q is reported, and no 12 of its words carry their checksum", listed)
	}
}

// The lines, from 1, that hold a valid BIP-39 phrase outside every public one, in any case and with anything but a
// letter between its words.
func privateSeedLines(text string) []int {
	var found []int
	for index, line := range strings.Split(text, "\n") {
		if holdsPrivateSeed(line) {
			found = append(found, index+1)
		}
	}
	return found
}

func holdsPrivateSeed(line string) bool {
	words := strings.FieldsFunc(strings.ToLower(line), func(r rune) bool { return r < 'a' || r > 'z' })
	run := 0
	for index, word := range words {
		if _, known := bip39.GetWordIndex(word); !known {
			run = 0
			continue
		}
		run++
		for size := 12; size <= min(run, 24); size += 3 {
			phrase := strings.Join(words[index+1-size:index+1], " ")
			if CheckMnemonic(phrase) == nil && !slices.ContainsFunc(publicMnemonics, func(public string) bool {
				return strings.Contains(" "+public+" ", " "+phrase+" ")
			}) {
				return true
			}
		}
	}
	return false
}
