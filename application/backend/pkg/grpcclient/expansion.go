package grpcclient

import (
	"errors"
	"fmt"

	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Each decoded entry (a message, a map entry, an element of a repeated bytes or string field) costs a heap object of
// some 30 to 200 bytes whatever its size on the wire, so a node's answer of empty entries decodes to many times its
// size: 8 MiB of empty Tron logs took 481 MiB (round 29, PROV-43). Refused before decoding, an answer may list no
// more entries than one per minEntryBytes, past an allowance; the densest valid ones, a log of its address alone
// and a TRC-10 balance in an account's map, take 25 and 13.
const minEntryBytes = 8

// java-tron never reads a transaction's auths, so anyone may fill a valid block (2,001,000 bytes) with empty ones.
const entryAllowance = 1 << 20

// Nor more than the receive limit's worth of the cheapest valid logs, 24 bytes each, so an answer of smaller invalid
// entries holds no more heap than the largest valid one. A test lowers it.
var maxAnswerEntries = MaxResponseBytes / 24

var errAnswerExpands = errors.New("the answer lists more entries than its size holds in any valid answer")

// protobuf-go's own nesting limit: proto.Unmarshal refuses deeper.
const maxNesting = 10_000

// The proto codec, after counting the answer's entries on the wire.
type boundedCodec struct{}

// Unnamed: a forced codec's name becomes the call's content-type suffix (application/grpc+proto), which a
// provider's gateway may not take; unnamed, the call sends application/grpc as the default codec does.
func (boundedCodec) Name() string { return "" }

func (boundedCodec) Marshal(v any) (mem.BufferSlice, error) {
	return encoding.GetCodecV2("proto").Marshal(v)
}

func (boundedCodec) Unmarshal(data mem.BufferSlice, v any) error {
	message, ok := v.(proto.Message)
	if !ok {
		return fmt.Errorf("grpcclient: %T is not a proto message", v)
	}
	buffer := data.MaterializeToBuffer(mem.DefaultBufferPool())
	defer buffer.Free()
	wire := buffer.ReadOnlyData()
	entries, err := countEntries(wire, message.ProtoReflect().Descriptor(), 0)
	if err != nil {
		return err
	}
	if entries > min(len(wire)/minEntryBytes+entryAllowance, maxAnswerEntries) {
		return fmt.Errorf("%w: %d entries in %d bytes", errAnswerExpands, entries, len(wire))
	}
	return proto.Unmarshal(wire, message)
}

func countEntries(wire []byte, message protoreflect.MessageDescriptor, depth int) (int, error) {
	if depth > maxNesting {
		return 0, errors.New("grpcclient: the answer nests deeper than protobuf decodes")
	}
	entries := 0
	for len(wire) > 0 {
		number, kind, n := protowire.ConsumeTag(wire)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		wire = wire[n:]
		// An unknown field is kept as its bytes.
		field := message.Fields().ByNumber(number)
		repeated := field != nil && field.Cardinality() == protoreflect.Repeated
		if kind != protowire.BytesType {
			if n = protowire.ConsumeFieldValue(number, kind, wire); n < 0 {
				return 0, protowire.ParseError(n)
			}
			wire = wire[n:]
			// An unpacked repeated scalar: one element per tag.
			if repeated {
				entries++
			}
			continue
		}
		value, n := protowire.ConsumeBytes(wire)
		if n < 0 {
			return 0, protowire.ParseError(n)
		}
		wire = wire[n:]
		switch {
		case field == nil:
		case field.Message() != nil:
			inner, err := countEntries(value, field.Message(), depth+1)
			if err != nil {
				return 0, err
			}
			entries += 1 + inner
		case repeated && (field.Kind() == protoreflect.BytesKind || field.Kind() == protoreflect.StringKind):
			entries++
		case repeated:
			entries += packedElements(field.Kind(), value)
		}
	}
	return entries, nil
}

// A packed run decodes to one 4- or 8-byte element per value, from as little as one byte on the wire.
func packedElements(kind protoreflect.Kind, run []byte) int {
	switch kind {
	case protoreflect.Fixed32Kind, protoreflect.Sfixed32Kind, protoreflect.FloatKind:
		return len(run) / 4
	case protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind, protoreflect.DoubleKind:
		return len(run) / 8
	}
	// A varint ends on its first byte below 0x80.
	ends := 0
	for _, b := range run {
		if b < 0x80 {
			ends++
		}
	}
	return ends
}
