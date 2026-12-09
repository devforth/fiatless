package javaproto_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/javaproto"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"
	_ "google.golang.org/protobuf/types/known/structpb"
)

// java is protobuf-java 3.25.8's answer: "refused", or the hex of its parse with unknown fields cleared.
type javaCase struct {
	name, kind, payload, java string
}

const (
	ownerField = "0a1541296832f09690e97e95e86aab6a2f7ae1507de639"
	toField    = "1215412fc5c1f1d07949af2f7a38ec7e1e8e3c44905938"
	transfer   = ownerField + toField
)

// depth groups nested inside each other, as start and end tags in hex.
func groups(start, end string, depth int) string {
	return strings.Repeat(start, depth) + strings.Repeat(end, depth)
}

// Value{list_value{values: ...}} levels deep around Value{bool_value: true, inner...}: two messages a level.
func nestedValues(levels int, inner ...byte) string {
	body := append(protowire.AppendVarint(protowire.AppendTag(nil, 4, protowire.VarintType), 1), inner...)
	for i := 0; i < levels; i++ {
		list := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), body)
		body = protowire.AppendBytes(protowire.AppendTag(nil, 6, protowire.BytesType), list)
	}
	return hex.EncodeToString(body)
}

// One case per rule, each also in the corpus under the same name with the same bytes and answer.
var rules = []javaCase{
	{"incident-nile-9c78f385", "TransferContract", transfer + "188094ebdc03" + "9880808010" + "01", transfer + "1801"},
	{"tag10-last-byte-7f", "TransferContract", transfer + "9880808080808080807f07", transfer + "1807"},
	{"tag11-malformed", "TransferContract", transfer + "988080808080808080800107", "refused"},
	{"tag-field-zero-after-truncation", "TransferContract", transfer + "808080801007", "refused"},
	{"tag-truncated-to-owner", "TransferContract",
		transfer + "1805" + "8a80808020" + "1541a614f803b6fd780986a42c78ec9c7f77e6ded13c",
		"0a1541a614f803b6fd780986a42c78ec9c7f77e6ded13c" + toField + "1805"},
	{"tag-truncated-wire-type-6", "TransferContract", transfer + "1805" + "9e80808010" + "01", "refused"},
	{"tag-truncated-end-group-top-level", "TransferContract", transfer + "1805" + "9c80808010", "refused"},
	{"amount-ten-bytes-last-00", "TransferContract", transfer + "188094ebdc838080808000", transfer + "188094ebdc838080808001"},
	{"amount-ten-bytes-last-7f", "TransferContract", transfer + "188094ebdc83808080807f", transfer + "188094ebdc838080808001"},
	{"amount-nine-bytes-max", "TransferContract", transfer + "18ffffffffffffffff7f", transfer + "18ffffffffffffffff7f"},
	{"amount-duplicate-explicit-zero-last", "TransferContract", transfer + "188094ebdc03" + "1800", transfer},
	{"amount-as-length-delimited", "TransferContract", transfer + "1a058094ebdc03", transfer},
	{"owner-length-five-bytes-high-bits", "TransferContract",
		"0a" + "9580808010" + ownerField[4:] + toField + "1802", transfer + "1802"},
	{"owner-length-negative", "TransferContract", "0a" + "ffffffff0f" + ownerField[4:] + toField + "1802", "refused"},
	{"owner-length-bit31-after-truncation", "TransferContract",
		"0a" + "8080808028" + ownerField[4:] + toField + "1802", "refused"},
	{"owner-length-past-end", "TransferContract", "0a63" + ownerField[4:], "refused"},
	{"unknown-varint-ten-bytes-last-7f", "TransferContract", transfer + "1802" + "a006" + "8580808080808080807f",
		transfer + "1802"},
	{"unknown-fixed64-truncated", "TransferContract", transfer + "1802" + "a906" + "00000000000000", "refused"},
	{"unknown-group-end-high-bits", "TransferContract", transfer + "1802" + "c306" + "0801" + "c486808070",
		transfer + "1802"},
	{"unknown-group-end-mismatch", "TransferContract", transfer + "1802" + "c306" + "0801" + "cc06", "refused"},
	{"unknown-group-unterminated", "TransferContract", transfer + "1802" + "c306" + "0801", "refused"},
	{"end-group-top-level", "TransferContract", transfer + "1802" + "c406", "refused"},
	{"wire-type-7-known-number", "TransferContract", transfer + "1802" + "1f00", "refused"},
	{"unknown-groups-nested-100", "TransferContract", transfer + "1802" + groups("c306", "c406", 100), transfer + "1802"},
	{"unknown-groups-nested-101", "TransferContract", transfer + "1802" + groups("c306", "c406", 101), "refused"},
	{"proposal-map-entry-groups-nested-99", "ProposalCreateContract",
		ownerField + "12ca01" + "08011002" + groups("4b", "4c", 99), ownerField + "120408011002"},
	{"proposal-map-entry-groups-nested-100", "ProposalCreateContract",
		ownerField + "12cc01" + "08011002" + groups("4b", "4c", 100), "refused"},
	{"proposal-map-duplicate-key-last-wins", "ProposalCreateContract",
		ownerField + "120408051006" + "120408051009", ownerField + "120408051009"},
	{"create-new-contract-twice-explicit-zero-last", "CreateSmartContract",
		ownerField + "121f" + ownerField + "220460806040" + "2807" + "1202" + "2800", ownerField + "121d" + ownerField + "220460806040"},
	{"create-name-utf8-surrogate", "CreateSmartContract",
		ownerField + "1224" + ownerField + "220460806040" + "2801" + "3a03eda080", "refused"},
	{"value-nested-lists-50", "google.protobuf.Value", nestedValues(50), nestedValues(50)},
	{"value-nested-lists-51", "google.protobuf.Value", nestedValues(51), "refused"},
	// An empty list_value is a message at depth 101: java refuses to enter it.
	{"value-nested-lists-50-then-empty-list", "google.protobuf.Value", nestedValues(50, 0x32, 0x00), "refused"},
	{"value-number-truncated", "google.protobuf.Value", "11" + "00000000000000", "refused"},
	{"value-number-twice-last-wins", "google.protobuf.Value",
		"11" + "0000000000000000" + "9180808010" + "0000000000000040", "110000000000000040"},
	{"delegate-lock-ten-bytes-zero-low", "DelegateResourceContract",
		ownerField + "1801" + "2215412fc5c1f1d07949af2f7a38ec7e1e8e3c44905938" + "28" + "80808080808080808000",
		ownerField + "1801" + "2215412fc5c1f1d07949af2f7a38ec7e1e8e3c44905938" + "2801"},
	{"packed-bools-ten-byte-element", "MerklePath", "120b" + "80808080808080808000" + "01", "12020101"},
	{"packed-bools-truncated-element", "MerklePath", "12020180", "refused"},
	{"any-value-behind-truncated-tag", "Any", "120101" + "9280808010" + "0102", "120102"},
}

func newMessage(t *testing.T, kind string) proto.Message {
	t.Helper()
	switch kind {
	case "Transaction":
		return &core.Transaction{}
	case "Any":
		return &anypb.Any{}
	}
	name := protoreflect.FullName("protocol." + kind)
	if strings.HasPrefix(kind, "google.protobuf.") {
		name = protoreflect.FullName(kind)
	}
	messageType, err := protoregistry.GlobalTypes.FindMessageByName(name)
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return messageType.New().Interface()
}

func agreesWithJava(t *testing.T, c javaCase) {
	t.Helper()
	payload, err := hex.DecodeString(c.payload)
	if err != nil {
		t.Fatalf("%s: %v", c.name, err)
	}
	message := newMessage(t, c.kind)
	err = javaproto.Unmarshal(payload, message)
	if c.java == "refused" {
		if !errors.Is(err, javaproto.ErrRefused) {
			t.Errorf("%s: protobuf-java refuses, we returned %v", c.name, err)
		}
		return
	}
	if err != nil {
		t.Errorf("%s: protobuf-java parses it, we refused: %v", c.name, err)
		return
	}
	got, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := hex.DecodeString(c.java); !bytes.Equal(got, want) {
		t.Errorf("%s: decoded %x, protobuf-java decoded %s", c.name, got, c.java)
	}
}

func TestEachRuleDecodesAsProtobufJavaDid(t *testing.T) {
	for _, c := range rules {
		agreesWithJava(t, c)
	}
}

// Hand-made encodings, mutations of real Nile and mainnet bodies, and random bodies of all 39 contract types.
func TestCorpusDecodesAsProtobufJavaDid(t *testing.T) {
	file, err := os.Open("testdata/java-corpus.tsv.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewScanner(unzipped)
	reader.Buffer(make([]byte, 1<<20), 1<<24)
	byName := map[string]javaCase{}
	verdicts := map[bool]int{}
	for reader.Scan() {
		columns := strings.Split(reader.Text(), "\t")
		if len(columns) != 4 {
			t.Fatalf("corpus line %q", reader.Text())
		}
		c := javaCase{name: columns[0], kind: columns[1], payload: columns[2], java: columns[3]}
		agreesWithJava(t, c)
		byName[c.name] = c
		verdicts[c.java == "refused"]++
	}
	if err := reader.Err(); err != nil {
		t.Fatal(err)
	}
	if verdicts[false] != 3964 || verdicts[true] != 2397 {
		t.Fatalf("corpus holds %d parsed and %d refused cases, want 3964 and 2397", verdicts[false], verdicts[true])
	}
	for _, rule := range rules {
		if byName[rule.name] != rule {
			t.Errorf("rule %s is not the corpus case the jar answered: %+v", rule.name, byName[rule.name])
		}
	}
}
