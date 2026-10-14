package utils

import (
	"crypto/ecdsa"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/ethereum/go-ethereum/crypto"
	bip39 "github.com/tyler-smith/go-bip39"
	"golang.org/x/text/unicode/norm"
)

// Each reads after the setting's name, and none says anything about the value.
var (
	ErrNotBIP39 = errors.New("is not a BIP39 seed phrase: it must be 12, 15, 18, 21 or 24 " +
		"lower-case words from the BIP39 English list, with a valid checksum")
	ErrMnemonicSpacing        = errors.New("must be its words separated by single spaces")
	ErrPassphraseNotNFKD      = errors.New("must be in Unicode NFKD form, as standard wallets read it")
	ErrPassphraseNotPrintable = errors.New("must be printable characters with nothing around them")
)

// nil when standard wallets restore from the phrase the keys derived here.
func CheckMnemonic(mnemonic string) error {
	if !bip39.IsMnemonicValid(mnemonic) {
		return ErrNotBIP39
	}
	// go-bip39 checks the words between any whitespace, then hashes the string as given.
	if mnemonic != strings.Join(strings.Fields(mnemonic), " ") {
		return ErrMnemonicSpacing
	}
	return nil
}

// BIP39 wallets hash the passphrase's NFKD form; this package hashes it as given.
func CheckPassphrase(passphrase string) error {
	if !norm.NFKD.IsNormalString(passphrase) {
		return ErrPassphraseNotNFKD
	}
	// A paper backup cannot show them, and a hardware wallet cannot type them.
	if strings.TrimSpace(passphrase) != passphrase || strings.ContainsFunc(passphrase, func(r rune) bool {
		return !unicode.IsPrint(r) || r == '\u2800' ||
			unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
	}) {
		return ErrPassphraseNotPrintable
	}
	return nil
}

// The phrases NewKeyFromMnemonic derives from: NewSeedWithErrorChecking also checks the words between ASCII spaces.
func DerivableMnemonic(mnemonic string) bool {
	_, err := bip39.MnemonicToByteArray(mnemonic)
	return err == nil
}

// Published phrases are swept by bots within seconds, whatever passphrase comes with them.
func PublicMnemonic(mnemonic string) bool {
	return slices.Contains(publicMnemonics, strings.Join(strings.Fields(mnemonic), " "))
}

var publicMnemonics = []string{
	// BIP39 English test vectors (Trezor's vectors.json).
	"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about",
	"legal winner thank year wave sausage worth useful legal winner thank yellow",
	"letter advice cage absurd amount doctor acoustic avoid letter advice cage above",
	"zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo wrong",
	"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon agent",
	"legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful legal will",
	"letter advice cage absurd amount doctor acoustic avoid letter advice cage absurd amount doctor acoustic " +
		"avoid letter always",
	"zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo when",
	"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon " +
		"abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art",
	"legal winner thank year wave sausage worth useful legal winner thank year wave sausage worth useful " +
		"legal winner thank year wave sausage worth title",
	"letter advice cage absurd amount doctor acoustic avoid letter advice cage absurd amount doctor acoustic " +
		"avoid letter advice cage absurd amount doctor acoustic bless",
	"zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo zoo vote",
	"ozone drill grab fiber curtain grace pudding thank cruise elder eight picnic",
	"gravity machine north sort system female filter attitude volume fold club stay feature office ecology " +
		"stable narrow fog",
	"hamster diagram private dutch cause delay private meat slide toddler razor book happy fancy gospel " +
		"tennis maple dilemma loan word shrug inflict delay length",
	"scheme spot photo card baby mountain device kick cradle pact join borrow",
	"horn tenant knee talent sponsor spell gate clip pulse soap slush warm silver nephew swap uncle crack brave",
	"panda eyebrow bullet gorilla call smoke muffin taste mesh discover soft ostrich alcohol speed nation " +
		"flash devote level hobby quick inner drive ghost inside",
	"cat swing flag economy stadium alone churn speed unique patch report train",
	"light rule cinnamon wrap drastic word pride squirrel upgrade then income fatal apart sustain crack " +
		"supply proud access",
	"all hour make first leader extend hole alien behind guard gospel lava path output census museum " +
		"junior mass reopen famous sing advance salt reform",
	"vessel ladder alter error federal sibling chat ability sun glass valve picture",
	"scissors invite lock maple supreme raw rapid void congress muscle digital elegant little brisk hair " +
		"mango congress clump",
	"void come effort suffer camp survey warrior heavy shoot primary clutch crush open amazing screen " +
		"patrol group space point ten exist slush involve unfold",
	// go-bip39's own vectors, the library this package derives with.
	"jelly better achieve collect unaware mountain thought cargo oxygen act hood bridge",
	"renew stay biology evidence goat welcome casual join adapt armor shuffle fault little machine walk " +
		"stumble urge swap",
	"dignity pass list indicate nasty swamp pool script soccer toe leaf photo multiply desk host tomato " +
		"cradle drill spread actor shine dismiss champion exotic",
	"afford alter spike radar gate glance object seek swamp infant panel yellow",
	"indicate race push merry suffer human cruise dwarf pole review arch keep canvas theme poem divorce " +
		"alter left",
	"clutch control vehicle tonight unusual clog visa ice plunge glimpse recipe series open hour vintage " +
		"deposit universe tip job dress radar refuse motion taste",
	"turtle front uncle idea crush write shrug there lottery flower risk shell",
	"kiss carry display unusual confirm curtain upgrade antique rotate hello void custom frequent obey nut " +
		"hole price segment",
	"exile ask congress lamp submit jacket era scheme attend cousin alcohol catch course end lucky hurt " +
		"sentence oven short ball bird grab wing top",
	"board flee heavy tunnel powder denial science ski answer betray cargo cat",
	"board blade invite damage undo sun mimic interest slam gaze truly inherit resist great inject rocket " +
		"museum chief",
	"beyond stage sleep clip because twist token leaf atom beauty genius food business side grid unable " +
		"middle armed observe pair crouch tonight away coconut",
	// Hardhat and Foundry.
	"test test test test test test test test test test test junk",
	// Truffle's develop network.
	"candy maple cake sugar pudding cream honey rich smooth crumble sweet treat",
	// Ganache's deterministic mode.
	"myth like bonus scare over problem client lizard pioneer submit female collect",
	// Widely copied examples: the Solana cookbook, ethereum.org's ethers.js page, wallet-core's tests,
	// bitcoin_flutter's README and wallet-core's samples.
	"pill tomorrow foster begin walnut borrow virtual kick shift mutual shoe scatter",
	"announce room limb pattern dry unit scale effort smooth jazz weasel alcohol",
	"shoot island position soft burden budget tooth cruel issue economy destroy above",
	"praise you muffin lion enable neck grocery crumble super myself license ghost",
	"ripple scissors kick mammal hire column oak again sun offer wealth tomorrow wagon turn fatal",
}

// purpose arrives already hardened; coin and account are hardened here.
func NewKeyFromMasterKey(masterKey *hdkeychain.ExtendedKey, purpose uint32, coin uint32, account uint32, chain uint32, address_index uint32) (*hdkeychain.ExtendedKey, error) {
	child := masterKey
	for _, index := range []uint32{purpose, hdkeychain.HardenedKeyStart + coin, hdkeychain.HardenedKeyStart + account, chain, address_index} {
		var err error
		if child, err = child.Derive(index); err != nil {
			return nil, err
		}
	}
	return child, nil
}

func NewKeyFromMnemonic(mnemonic string, passphrase string, purpose uint32, coin uint32, account uint32, chain uint32, address_index uint32) (*hdkeychain.ExtendedKey, error) {
	seed, err := bip39.NewSeedWithErrorChecking(mnemonic, passphrase)
	if err != nil {
		return nil, err
	}

	// The network only stamps xprv/xpub version bytes, which nothing reads; derivation is network-independent.
	masterKey, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		return nil, err
	}

	return NewKeyFromMasterKey(masterKey, purpose, coin, account, chain, address_index)
}

// On go-ethereum's curve, so downstream signing and address derivation see one key type.
func NewECDSAKeyFromBip32Key(key *hdkeychain.ExtendedKey) (*ecdsa.PrivateKey, error) {
	priv, err := key.ECPrivKey()
	if err != nil {
		return nil, err
	}
	return crypto.ToECDSA(priv.Serialize())
}
