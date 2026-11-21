package address

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAClassicAddressDecodesToItsAccountID(t *testing.T) {
	for address, want := range map[string]string{
		"rrrrrrrrrrrrrrrrrrrrrhoLvTp":        "0000000000000000000000000000000000000000",
		"rrrrrrrrrrrrrrrrrrrrBZbvji":         "0000000000000000000000000000000000000001",
		"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh": "b5f762798a53d543a014caf8b297cff8f2f937e8",
	} {
		if accountID, err := AccountID(address); err != nil || hex.EncodeToString(accountID) != want {
			t.Fatalf("%s = %x, %v; want %s", address, accountID, err, want)
		}
	}
}

// Round 29: xrpl-go panicked on a rune past U+00FF, and on invalid UTF-8, which a JSON decoder turns into U+FFFD.
func TestAnythingButAClassicAddressIsRefusedWithoutAPanic(t *testing.T) {
	for name, value := range map[string]string{
		"a rune past Latin-1":    "r" + string(rune(0x100)) + "HLEki1YfZjqB5i34zsC5qGBkjj7mN44A",
		"the replacement rune":   "r�HLEki1YfZjqB5i34zsC5qGBkjj7mN44A",
		"invalid UTF-8":          "r\xffHLEki1YfZjqB5i34zsC5qGBkjj7mN44A",
		"Latin-1 outside base58": "réHLEki1YfZjqB5i34zsC5qGBkjj7mN44A",
		"a zero":                 "r0HLEki1YfZjqB5i34zsC5qGBkjj7mN44A",
		"surrounding space":      " rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh",
		"a bad checksum":         "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTi",
		"empty":                  "",
		"a megabyte":             strings.Repeat("r", 1<<20),
		"one past the longest":   "r" + strings.Repeat("H", 35),
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("panicked: %v", recovered)
				}
			}()
			if _, err := AccountID(value); !errors.Is(err, ErrInvalid) {
				t.Fatalf("= %v, want ErrInvalid", err)
			}
		})
	}
}

// The decoder's cost grows with the square of the length: a node's megabyte would take it minutes.
func TestALongStringOfTheAlphabetIsRefusedAtOnce(t *testing.T) {
	started := time.Now()
	if _, err := AccountID(strings.Repeat("H", 1<<20)); !errors.Is(err, ErrInvalid) || time.Since(started) > time.Second {
		t.Fatalf("a megabyte of one character = %v after %s, want refused at once", err, time.Since(started))
	}
}

func FuzzAccountIDNeverPanics(f *testing.F) {
	f.Add("rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh")
	f.Add("r" + string(rune(0x100)) + "HLEki1YfZjqB5i34zsC5qGBkjj7mN44A")
	f.Add("r\xffHLEki1YfZjqB5i34zsC5qGBkjj7mN44A")
	f.Fuzz(func(t *testing.T, value string) {
		if accountID, err := AccountID(value); err == nil && len(accountID) != 20 {
			t.Fatalf("%q decoded to %d bytes", value, len(accountID))
		}
	})
}
