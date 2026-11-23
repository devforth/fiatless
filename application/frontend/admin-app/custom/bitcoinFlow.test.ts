import test from 'node:test';
import assert from 'node:assert/strict';
import { feeSatoshis, flowFacts, flowFee, flowPreview, formatSatoshis, satoshiText, totalSatoshis, opReturnText, showsFlowPanel, type BitcoinFlow } from './bitcoinFlow.js';

const entries = (...values: (string | null)[]) => values.map((value_sats, index) => ({ index, value_sats }));

test('Bitcoin amounts, totals, and fees retain every satoshi without floating point', () => {
  assert.equal(totalSatoshis(entries('9007199254740993', '1')), '9007199254740994');
  assert.equal(formatSatoshis('9007199254740993', 'BTC'), '90,071,992.54740993');
  assert.equal(formatSatoshis('9007199254740993', 'sat'), '9,007,199,254,740,993');
  assert.equal(formatSatoshis('1', 'BTC'), '0.00000001');
  assert.equal(formatSatoshis('0', 'BTC'), '0.00000000');
  assert.equal(feeSatoshis(entries('50000', '50000'), entries('99612', '0')), '388');
});

test('missing prevouts, malformed amounts, and coinbase never imply zero input or fee', () => {
  assert.equal(totalSatoshis(entries('1000', null)), null);
  assert.equal(totalSatoshis([]), null);
  assert.equal(feeSatoshis(entries(null), entries('1000')), null);
  assert.equal(feeSatoshis([{ index: 0, value_sats: null, coinbase: true }], entries('625000000')), null);
  assert.equal(feeSatoshis(entries('1'), entries('2')), null);
  for (const value of ['-1', '1e8', '1.5', 'NaN']) assert.equal(formatSatoshis(value, 'BTC'), 'Unavailable');
});

test('large flows keep zero outputs and group the remaining outputs without dropping value', () => {
  const rows = entries('1', '2', '0', '4', '5', '6');
  const preview = flowPreview(rows);
  assert.equal(preview.length, 4);
  assert.deepEqual(preview.slice(0, 3).map(row => row.entry?.index), [0, 1, 2]);
  assert.equal(preview[3].count, 3);
  assert.equal(preview[3].value_sats, '15');
  assert.equal(flowPreview(entries('1', '2', '3', '4')).length, 4);
});

test('OP_RETURN displays valid pushed text, leaving binary and malformed scripts as hex', () => {
  assert.equal(opReturnText('6a0548656c6c6f'), 'Hello');
  assert.equal(opReturnText('6a4c0548656c6c6f'), 'Hello');
  assert.equal(opReturnText('6a4d050048656c6c6f'), 'Hello');
  assert.equal(opReturnText('6a4e0500000048656c6c6f'), 'Hello');
  assert.equal(opReturnText('6a0248690320e282'), null, 'invalid UTF-8 must not be invented as replacement text');
  assert.equal(opReturnText('6a02486902c2a3'), 'Hi £');
  for (const hex of ['6a', '6a6', '6a4d01', '6a05ff', '6a0100', '6a51', '5120', '6a01ff']) assert.equal(opReturnText(hex), null);
});

test('an S amount drops trailing zeros in BTC and groups satoshis, never through a float', () => {
  assert.equal(satoshiText('120000', 'BTC'), '0.0012 BTC');
  assert.equal(satoshiText('100000000', 'BTC'), '1 BTC');
  assert.equal(satoshiText('10000000000', 'BTC'), '100 BTC');
  assert.equal(satoshiText('0', 'BTC'), '0 BTC');
  assert.equal(satoshiText('9007199254740993', 'BTC'), '90,071,992.54740993 BTC');
  assert.equal(satoshiText('589141', 'sat'), '589,141 sat');
  assert.equal(satoshiText(null, 'BTC'), 'Unavailable');
});

const flow = (patch: Partial<BitcoinFlow>): BitcoinFlow => ({
  supported: true, status: 'available', inputs_visible: true, outputs_visible: true,
  inputs: [{ index: 0, value_sats: '589141', address: 'tb1pjhaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04ha' }],
  outputs: [{ index: 0, value_sats: '120000', address: 'tb1p3zaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaayhpq' }, { index: 1, value_sats: '469000', address: 'tb1pchaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaxxxx' }],
  ...patch,
});

test('a payment drawer lists each input and output beside its address, then the fee the two leave', () => {
  assert.deepEqual(flowFacts(flow({})), [
    { label: 'Input', value: '0.00589141 BTC', note: 'tb1pjh…04ha' },
    { label: 'Output', value: '0.0012 BTC', note: 'tb1p3z…yhpq' },
    { label: 'Output', value: '0.00469 BTC', note: 'tb1pch…xxxx' },
    { label: 'Network fee', value: '0.00000141 BTC', note: '', muted: false },
  ]);
  // Without a side's key that side and the fee it would reveal read Withheld; a long side says how many more it holds.
  assert.deepEqual(flowFacts(flow({ inputs_visible: false, outputs_visible: false, inputs: [], outputs: [] })).map((row) => [row.label, row.value]),
    [['Inputs', 'Withheld'], ['Outputs', 'Withheld'], ['Network fee', 'Withheld']]);
  const many = flowFacts(flow({ outputs: Array.from({ length: 9 }, (_, index) => ({ index, value_sats: '1', script_type: 'nulldata' })) }), 6);
  assert.deepEqual(many.slice(1, 3).map((row) => [row.label, row.note]), [['Output', 'Data'], ['Output', 'Data']]);
  assert.deepEqual(many.at(-2), { label: 'Outputs', value: '3 more', note: '', muted: true });
  assert.equal(flowFacts(flow({ inputs: [{ index: 0, value_sats: null, coinbase: true }] }))[0].value, 'Coinbase');
  assert.equal(flowFacts(flow({ inputs: [{ index: 0, value_sats: null, coinbase: true }] })).at(-1)?.value, 'None');
  assert.deepEqual(flowFacts(flow({ status: 'unavailable' })), [{ label: 'Inputs and outputs', value: 'Unavailable', note: '', muted: true }]);
});

test('a transaction page shows the fee the two sides leave only to a viewer of both, and the recorded one without an answer', () => {
  const both = { from: true, to: true };
  assert.equal(flowFee(flow({}), both, 'BTC'), '0.00000141 BTC');
  assert.equal(flowFee(flow({}), both, 'sat'), '141 sat');
  for (const [patch, keys] of [[{ inputs_visible: false }, both], [{ outputs_visible: false }, both], [{}, { from: false, to: true }], [{}, { from: true, to: false }]] as const) {
    assert.equal(flowFee(flow(patch), keys, 'BTC'), 'Withheld', JSON.stringify([patch, keys]));
  }
  assert.equal(flowFee(null, both, 'BTC'), null);
  assert.equal(flowFee(flow({ status: 'unavailable' }), both, 'BTC'), null);
  assert.equal(flowFee(flow({ inputs: [{ index: 0, value_sats: null }] }), both, 'BTC'), null, 'an unknown input value leaves the recorded fee');
});

test('the panel is absent where evidence can never exist, and waits for the answer only on Bitcoin', () => {
  assert.equal(showsFlowPanel({ supported: true, retryable: false }, false, true), false, 'mainnet answers once and for all');
  assert.equal(showsFlowPanel({ supported: false, retryable: false }, false, true), false);
  assert.equal(showsFlowPanel({ supported: true }, false, false), true, 'a node that answered unavailable can be retried');
  assert.equal(showsFlowPanel({ supported: true, retryable: true }, false, false), true);
  assert.equal(showsFlowPanel(null, true, true), true);
  assert.equal(showsFlowPanel(null, true, false), false, 'another chain shows nothing while it loads');
  assert.equal(showsFlowPanel(null, false, true), false);
});
