package tron

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"slices"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/anypb"
)

// A recorded Nile block's signatures recover to the senders the chain took them from.
func TestTheSignersOfARecordedBlockAreItsSenders(t *testing.T) {
	envelope, err := nileWireSource(t).Block(context.Background(), nileWireBlock)
	if err != nil {
		t.Fatal(err)
	}
	senders := map[string]string{}
	for _, observation := range envelope.Observations {
		senders[observation.TxHash] = observation.From
	}
	block, _ := nileWireAnswers(t)
	for _, transaction := range block.Transactions {
		id := hex.EncodeToString(transaction.Txid)
		if signers, sender := signedBy(transaction); senders[id] == "" || sender != senders[id] ||
			!slices.Equal(signers, []string{sender}) {
			t.Errorf("transaction %s is signed by %v, sent by %q, want %s", id, signers, sender, senders[id])
		}
	}
}

// What java-tron's ECKey.signatureToKeyBytes takes for the same signature, and what it or this release refuses: one that
// does not recover proves nobody, takes no proof from the others, and leaves the sender unsure.
func TestASignatureIsReadAsJavaTronReadsIt(t *testing.T) {
	block, _ := nileWireAnswers(t)
	recorded := block.Transactions[0]
	signature := recorded.Transaction.Signature[0]
	one, sender := signedBy(recorded)
	if len(one) != 1 || len(signature) != 65 {
		t.Fatalf("premise: %d signature bytes by %v", len(signature), one)
	}
	id := signature[64] % 27
	// java-tron takes s past the curve's order and go-ethereum does not: s + n of the same signature.
	past := new(big.Int).Add(big.NewInt(12345), crypto.S256().Params().N).FillBytes(make([]byte, 32))
	for name, test := range map[string]struct {
		signature []byte
		read      bool
	}{
		"the id alone":                  {append(slices.Clone(signature[:64]), id), true},
		"the id past 27":                {append(slices.Clone(signature[:64]), id+27), true},
		"a compressed key's id":         {append(slices.Clone(signature[:64]), id+31), true},
		"a compressed key's id alone":   {append(slices.Clone(signature[:64]), id+4), true},
		"bytes past the 65th":           {append(slices.Clone(signature), 0xde, 0xad), true},
		"an id java-tron refuses":       {append(slices.Clone(signature[:64]), 35), false},
		"another one it refuses":        {append(slices.Clone(signature[:64]), 8), false},
		"s past the curve's order":      {slices.Concat(signature[:32], past, []byte{id}), false},
		"a byte short":                  {signature[:64], false},
		"a signature that is no number": {make([]byte, 65), false},
	} {
		alone, both, sent := one, append(slices.Clone(one), one...), sender
		if !test.read {
			alone, both, sent = nil, one, ""
		}
		if signers, got := signedBy(signedWith(recorded, test.signature)); !slices.Equal(signers, alone) || got != sent {
			t.Errorf("%s: signed by %v, sent by %q, want %v and %q", name, signers, got, alone, sent)
		}
		if signers, got := signedBy(signedWith(recorded, signature, test.signature)); !slices.Equal(signers, both) || got != sent {
			t.Errorf("%s beside a good one: signed by %v, sent by %q, want %v and %q", name, signers, got, both, sent)
		}
	}
	if signers, got := signedBy(signedWith(recorded)); signers != nil || got != "" {
		t.Errorf("with no signature: signed by %v, sent by %q, want nobody named", signers, got)
	}
}

func signedWith(transaction *api.TransactionExtention, signatures ...[]byte) *api.TransactionExtention {
	return &api.TransactionExtention{Txid: transaction.Txid,
		Transaction: &core.Transaction{RawData: transaction.Transaction.RawData, Signature: signatures}}
}

// The account a contract acts for is the sender only in a body java-tron reads: in one it refuses, whoever wrote it
// chose which owner stands before the damage. Its signers are proven all the same.
func TestTheSenderIsTheAccountAWholeBodyActsFor(t *testing.T) {
	block, _ := nileWireAnswers(t)
	recorded := block.Transactions[0]
	signers, _ := signedBy(recorded)
	owner, other := bytes.Repeat([]byte{0x41}, 21), append([]byte{0x41}, bytes.Repeat([]byte{0x77}, 20)...)
	named, err := NormalizeAddress(hex.EncodeToString(owner))
	if err != nil {
		t.Fatal(err)
	}
	const transfer = core.Transaction_Contract_TransferContract
	field := func(number protowire.Number, value []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, number, protowire.BytesType), value)
	}
	endOfNoGroup := []byte{0xc4, 0x06}
	for name, test := range map[string]struct {
		kind core.Transaction_Contract_ContractType
		body []byte
		want string
	}{
		"a transfer":                {transfer, slices.Concat(field(1, owner), field(2, other)), named},
		"a TRC-10 transfer":         {core.Transaction_Contract_TransferAssetContract, slices.Concat(field(1, other), field(2, owner)), named},
		"damage after the owner":    {transfer, slices.Concat(field(1, owner), endOfNoGroup), ""},
		"damage before the owner":   {transfer, slices.Concat(endOfNoGroup, field(1, owner)), ""},
		"damage between two owners": {transfer, slices.Concat(field(1, other), endOfNoGroup, field(1, owner)), ""},
		"a bad name past the owner": {core.Transaction_Contract_CreateSmartContract, slices.Concat(field(1, owner), field(2, field(7, []byte{0xff}))), ""},
		"no owner":                  {transfer, field(2, owner), ""},
		"a type nobody knows":       {77, field(1, owner), ""},
	} {
		contract := &core.Transaction_Contract{Type: test.kind, Parameter: &anypb.Any{Value: test.body}}
		signed := signedWith(recorded, recorded.Transaction.Signature...)
		signed.Transaction.RawData = &core.TransactionRaw{Contract: []*core.Transaction_Contract{contract}}
		if proven, sender := signedBy(signed); sender != test.want || !slices.Equal(proven, signers) {
			t.Errorf("%s: sent by %q, signed by %v, want %q and %v", name, sender, proven, test.want, signers)
		}
	}
}
