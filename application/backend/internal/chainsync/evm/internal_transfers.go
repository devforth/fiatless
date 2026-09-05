package evm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// traceTransferEvent is the one place a non-root native transfer becomes an
// event, for the live block walk (Observation.InternalTransfers) and the
// historical trace stream (DecodeTraceTransfer) alike, so the same internal
// transfer imported by either is one event key. A zero value is a valid
// observation with no event. Errors are already ErrInvalidObservation.
func traceTransferEvent(asset Asset, txHash, tracePath, from, to, valueAtomic string) (Event, string, bool, error) {
	path, err := canonicalTracePath(tracePath)
	if err != nil {
		return Event{}, "", false, observationError(err)
	}
	sender, senderBytes, err := normalizeFixedHex("trace sender address", from, 20)
	if err != nil || allZero(senderBytes) {
		if err == nil {
			err = errors.New("trace sender address cannot be zero")
		}
		return Event{}, "", false, observationError(err)
	}
	recipient, _, err := normalizeFixedHex("trace recipient address", to, 20)
	if err != nil {
		return Event{}, "", false, observationError(err)
	}
	value, err := parseAtomic("trace value", valueAtomic)
	if err != nil {
		return Event{}, "", false, observationError(err)
	}
	if value.Sign() == 0 {
		return Event{}, path, false, nil
	}
	effects, err := transferEffects(asset, sender, recipient, value)
	if err != nil {
		return Event{}, "", false, observationError(fmt.Errorf("trace value: %w", err))
	}
	return Event{
		EventKey:  "evm:" + txHash + ":native:trace:" + path,
		TxID:      txHash,
		EventKind: EventKindNativeTransfer,
		Effects:   effects,
	}, path, true, nil
}

// internalTransferEvents decodes a successful transaction's internal native
// transfers in trace order. A reverted transaction cannot carry any: the
// source lists only transfers of successful frames in successful
// transactions, so their presence means the adapter lied, as with logs.
func (d *Decoder) internalTransferEvents(txHash string, observation Observation) ([]Event, error) {
	if len(observation.InternalTransfers) == 0 {
		return nil, nil
	}
	if !observation.Succeeded {
		return nil, observationError(errors.New("reverted transaction contains internal transfers"))
	}
	events := make([]Event, 0, len(observation.InternalTransfers))
	seen := make(map[string]struct{}, len(observation.InternalTransfers))
	for index, transfer := range observation.InternalTransfers {
		event, path, ok, err := traceTransferEvent(d.native, txHash, transfer.TracePath, transfer.From, transfer.To, transfer.ValueAtomic)
		if err != nil {
			return nil, fmt.Errorf("internal transfer %d: %w", index, err)
		}
		if _, duplicate := seen[path]; duplicate {
			return nil, observationError(fmt.Errorf("duplicate internal transfer path %s", path))
		}
		seen[path] = struct{}{}
		if ok {
			events = append(events, event)
		}
	}
	return events, nil
}

// canonicalTracePath admits only "3", "0_2_1"-shaped paths: unsigned decimal
// indexes with no leading zeros, joined by underscores, each within int63.
func canonicalTracePath(path string) (string, error) {
	if path == "" || path != strings.TrimSpace(path) {
		return "", errors.New("trace path is required")
	}
	for _, part := range strings.Split(path, "_") {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return "", errors.New("trace path must contain canonical unsigned decimal indexes")
		}
		for _, character := range part {
			if character < '0' || character > '9' {
				return "", errors.New("trace path must contain canonical unsigned decimal indexes")
			}
		}
		if _, err := strconv.ParseUint(part, 10, 63); err != nil {
			return "", errors.New("trace path index exceeds persistence range")
		}
	}
	return path, nil
}
