package sweeps

import "math/big"

// The encoders refuse a zero amount, so the probe clears the amount word's last byte of 1.
func zeroAmount(data []byte, err error) ([]byte, error) {
	if err == nil {
		data[len(data)-1] = 0
	}
	return data, err
}

// The treasury's transfer to itself of nothing, then, if that is refused, of 1 unit: some tokens refuse any transfer
// of nothing, while a freeze or a pause refuses both. A refusal holds the token's sweeps; an error is no answer.
func RefusesTheTreasury(encode func(*big.Int) ([]byte, error), refuses func([]byte) (bool, error)) (bool, error) {
	nothing, err := zeroAmount(encode(big.NewInt(1)))
	if err != nil {
		return false, err
	}
	if refused, err := refuses(nothing); err != nil || !refused {
		return false, err
	}
	one, err := encode(big.NewInt(1))
	if err != nil {
		return false, err
	}
	return refuses(one)
}
