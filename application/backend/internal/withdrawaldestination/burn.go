package withdrawaldestination

// Solana's incinerator: the runtime burns what it holds.
const SolanaIncinerator = "1nc1nerator11111111111111111111111111111111"

// Known burn addresses beside each family's all-zero one, which its validator refuses on its own.
var (
	bitcoinBurnAddresses = map[string]bool{"1BitcoinEaterAddressDontSendf59kuE": true}
	evmBurnAddresses     = map[string]bool{"0x000000000000000000000000000000000000dEaD": true}
	solanaBurnAddresses  = map[string]bool{SolanaIncinerator: true}
	// XRPL's black holes: ACCOUNT_ONE, the name reservation account and the NaN account.
	xrplBurnAddresses = map[string]bool{
		"rrrrrrrrrrrrrrrrrrrrBZbvji": true, "rrrrrrrrrrrrrrrrrNAMEtxvNvQ": true, "rrrrrrrrrrrrrrrrrrrn5RM1rHd": true,
	}
)
