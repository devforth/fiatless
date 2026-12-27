---
title: "Custody"
---

# Custody

Every coin is held by keys that derive from a seed the api holds. This page says how to make a seed, how to check the
treasury it gives, and what happens when it changes.

## Seeds and the keys they derive {#seeds}

Each network has its own seed setting, such as `ETHEREUM_WALLET_MNEMONIC`, and an optional passphrase,
`ETHEREUM_WALLET_PASSPHRASE`. The same pair exists for `BSC`, `TRON`, `BITCOIN`, `SOLANA` and `XRPL`.
[Any other EVM network](../connect/evm-nodes.md#dynamic-networks) uses Ethereum's. Index 0 is the network's treasury,
and each customer address takes the next index:

| Network | Path |
|---|---|
| Ethereum, BSC and any other EVM network | `m/44'/60'/0'/0/<index>` |
| Tron | `m/44'/195'/0'/0/<index>` |
| XRPL | `m/44'/144'/0'/0/<index>` |
| Solana | `m/44'/501'/0'/0'/<index>'` |
| Bitcoin, test networks too | `m/86'/0'/0'/0/<index>` for P2TR, the default. `m/84'/0'/0'/0/<index>` when `BITCOIN_WALLET_ADDRESS_TYPE` chooses P2WPKH |

### What a seed must be {#seed-rules}

At every start Fiatless refuses, and leaves the network out:

- a published test phrase, whatever its passphrase: bots empty its addresses within seconds;
- a seed that is not BIP39 English, in lower-case words with single spaces;
- a passphrase that is not in Unicode NFKD, has spaces around it, or holds an invisible character.

The log and `/readyz` name the setting, never the words.

### Make a seed {#make-a-seed}

1. Generate 24 BIP39 words offline, on a hardware wallet or a computer that never goes online. SLIP-39 shares do not
   work.
2. Use the seed for one install and nothing else: no wallet app, no test, no other system.
3. Write it down, and keep the copies apart from each other and from the host.
4. Decide on a passphrase before the first start. If you lose it, the seed alone gives other keys.
5. Derive the treasury's address, index 0 above, with two independent tools. Keep it with the backup.

Use a separate seed for each network. EVM networks on one seed share their addresses, and a payment sent on the wrong
one of them credits nobody ([One seed on several networks](../connect/evm-nodes.md#one-seed)). Give the seed to the api
from your secret store ([Secrets](../connect/secrets.md#where-they-go)).

## Treasury binding {#treasury-binding}

A network's first start records its treasury: the address its seed gives at index 0. Every later start compares the seed
with that record. Never edit the row in `chain_signer_bindings`: it says where the money is.

### Check a treasury before you fund it {#check-a-treasury}

The first start binds whatever seed and passphrase it gets, a wrong one too. So before you send anything, compare the
treasury address on **Receive** with the one you derived offline, character by character.

If they differ, send nothing. Before the install takes any deposit, correct the secret, start on a new database and
check again. After the first deposit this way is closed.

### A start on another seed halts the network {#a-start-on-another-seed-halts-the-network}

If the seed, the passphrase or the Bitcoin address type gives another treasury, that network halts. It still credits
deposits, but issues no address, pays nothing and sweeps nothing. The other networks run. The console shows a red banner
with both treasuries, and [TreasuryBindingHalted](../alerts/recovery.md#treasurybindinghalted) fires.

**The normal way out: restore the seed** and passphrase of the bound treasury, and
[recreate the `api`](../install/configuration.md#apply-a-change). The network goes on with everything it held.

#### Start the network over with the current seed {#start-the-network-over-with-the-current-seed}

Only when the seed the api holds now is the one to keep, or a test network was reset. **This deletes the network's
customer addresses, payments, payouts and sweeps.**

1. Back up the database.
2. Finish or fail the network's unfinished payouts and sweeps: the start-over is refused until then. One already sent
   finishes only under the seed that signed it: if that seed is no longer set, put it back until it does.
3. Press **Start this network over with this seed** on the banner. Read what goes, type the network's name and give a
   reason. It takes `custom:treasury.rebind`, which only `security_admin` holds at first.
4. Restart the api. The network starts from the node's newest block, with its tokens and policies kept.
5. Have your integration create new customer addresses. Money sent to the old ones is credited to nobody.

Keep the old seed while any coins are left at the old treasury or the old customer addresses: only it can move them. A
merchant cannot reuse the `external_id` of a removed payout.

### A mistyped binding {#a-mistyped-binding}

The error `the bound treasury address was mistyped when bound; no seed derives it` means that someone wrote the row by
hand. Start the network over, as above, or start on a new database if the install has taken no deposit yet.

## Addresses used before Fiatless {#reused-addresses}

A seed that handed out addresses before gives the same ones again, from index 1. Fiatless checks each new customer
address on its node. One that was used before is marked **Used before Fiatless**
([UsedBeforeFiatless](../alerts/history.md#usedbeforefiatless)): new payments to it are credited, what it held before is
not, and it is never swept by itself.

**Start on a fresh seed.** If you cannot, raise the next index above every index the seed used, before the first
customer address.

### Raising the deposit index {#raise-the-deposit-index}

In the console open the network, then **Details**, and press **Raise…** beside **Deposit index**. Enter the highest index
used: the next address is handed out above it. It takes `custom:treasury.rebind`, which only `security_admin` holds at
first, and it works while a recovery is open.

It only raises, and it moves every network on that seed. To find the highest used index, derive the addresses in order
and look each up on an explorer, well past 20 unused ones in a row.

For an address already handed out: give the customer a new one after the raise. Move what arrives at the old one to the
treasury with its key, outside Fiatless, and press **Count**.

## Rare cases {#rare-cases}

### Someone else held the seed {#a-treasury-used-before-fiatless}

They could have signed a permit that moves the money later, and no check can see it
([permits](../connect/evm-nodes.md#permits)). The network's page says **Used before Fiatless** when the treasury itself
had activity before the first start. Unless that was your own funding, move the money to a treasury of a seed nobody
else held. An EVM node that keeps only recent state cannot answer this, and the page then shows nothing: look the
treasury up on an explorer.

### Bitcoin coins at other address types {#other-bitcoin-address-types}

Fiatless reads only the address type `BITCOIN_WALLET_ADDRESS_TYPE` names. Coins an older wallet left at the seed's other
types (`m/44'`, `m/49'`, or the other of `m/84'` and `m/86'`) are neither credited nor swept. Move them to the treasury
with a wallet that reads that path, then press **Count**.
