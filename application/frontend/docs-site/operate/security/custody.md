---
title: "Custody"
---

# Custody

Every coin an install holds is held by keys derived from a seed phrase that the api holds. This page says which keys,
how to make and keep each seed, how a network's treasury is bound to its seed, and what becomes of addresses a seed
used before Fiatless.

## Seeds and the keys they derive {#seeds}

Each network has its own seed setting, with an optional passphrase beside it: `ETHEREUM_WALLET_MNEMONIC`,
`BSC_WALLET_MNEMONIC`, `TRON_WALLET_MNEMONIC`, `BITCOIN_WALLET_MNEMONIC`, `SOLANA_WALLET_MNEMONIC` and
`XRPL_WALLET_MNEMONIC`, each with its `_PASSPHRASE`. [Any other EVM network](../connect/evm-nodes.md#dynamic-networks)
runs on Ethereum's seed and passphrase, at the same path, so its treasury and its customer addresses are the same
addresses as Ethereum's. A network runs only when its seed is set. Index 0 of a network's seed is its treasury, and
each customer address takes the next index, from 1:

| Network | Path | Notes |
|---|---|---|
| Ethereum, BSC and any other EVM network | `m/44'/60'/0'/0/<index>` | Coin type 60 on every EVM network |
| Tron | `m/44'/195'/0'/0/<index>` | |
| XRPL | `m/44'/144'/0'/0/<index>` | |
| Solana | `m/44'/501'/0'/0'/<index>'` | SLIP-0010, every level hardened. A wallet that derives another Solana path shows other addresses |
| Bitcoin | `m/86'/0'/0'/0/<index>` for P2TR, the default, or `m/84'/0'/0'/0/<index>` for P2WPKH | `BITCOIN_WALLET_ADDRESS_TYPE` chooses. Coin type 0 on every Bitcoin network, test networks included |

### What a seed must be {#seed-rules}

Every network refuses, at every start:

- a published test phrase, such as the BIP39 test vectors and the phrases development tools ship, whatever its
  passphrase: bots empty their addresses within seconds;
- a seed that is not BIP39 English, or not written as lower-case words separated by single spaces;
- a passphrase that is not in Unicode NFKD, has spaces around it, or holds a character a paper backup cannot show
  (a control character, an invisible one, a blank Braille cell).

Such a network is left out at start: the log and `/readyz` (its detail, which an `admin:metrics` key reads) name the
setting, never its words. A standard
BIP39 wallet reads every seed these rules let through as the same seed.

### Make a seed {#make-a-seed}

1. Generate 24 BIP39 words offline: on a hardware wallet, or a computer that is not and will not be online. Fiatless
   reads BIP39 seeds only, so not SLIP-39 shares.
2. Use each seed for one install and nothing else: no wallet app, no other system, no test. A seed someone else held
   can hold permits or permissions you cannot see ([Addresses used before Fiatless](#reused-addresses)).
3. Write it down and keep copies apart from each other and from the host, on metal where fire is a risk.
4. Decide on a passphrase before the first start. It is a second secret: lose it, and the seed derives other keys.
5. Derive the treasury's address, index 0 above, with two independent tools, and keep the address with the backup:
   it is what you compare in [Check a treasury before you fund it](#check-a-treasury).

The seed reaches the api through your secret store ([Secrets](../connect/secrets.md)), never a tracked file. A
separate seed per network is simplest. Networks that share an EVM seed share their addresses, so they hand out each
index once between them, and a payment to an address on the wrong network of them credits nobody
([One seed on several networks](../connect/evm-nodes.md#one-seed)).

## Treasury binding {#treasury-binding}

The first start of each network writes its binding, one row per network in `chain_signer_bindings`: the seed's
index-0 address and the path that produced it. It does so on every network, test and real alike. Every later start
derives the treasury again from the seed and compares it with the row. Nothing edits the row but the console's
start-over door below, which records the binding it replaced in `chain_signer_binding_revisions`.

### Check a treasury before you fund it {#check-a-treasury}

The first start binds whatever seed and passphrase the api holds. A wrong secret there binds a treasury that is not
your backup's, silently. So before anything is sent to a treasury, compare, character by character, the address you
derived offline (step 5 above) with the treasury the console shows (**Receive into the treasury** on the network's
page, or `main_address` in the row).

When they differ, the api holds another seed or passphrase than the one you reviewed. Send nothing to that treasury.
Before the install takes any deposit, correct the secret, recreate the database (drop it and deploy again,
[Deploy](../install/deploy.md)) and check again. Once it holds deposits there is no such way back.

### A treasury used before Fiatless {#a-treasury-used-before-fiatless}

Once a network is bound, at its first start and after it starts over, the api reads the bound treasury on chain as it
stood when the scanner first saw the binding: on EVM whether it had sent a transaction or held code, and on Tron,
XRPL, Solana and Bitcoin whether it had any activity at all. When it had, the network's page says **Used before
Fiatless** and the log names what was found (`treasury used before Fiatless`). Nothing is refused: the network runs.

The risk is a seed someone else held: a permit or permission they signed before can still move the treasury's money,
and no reading on chain rules out an EIP-2612 permit signed off chain. A treasury that reads as fresh is safe only
when nobody else ever held its seed. If the mark names a treasury you funded yourself before the first start, it is
that funding. If anyone else could have held the seed, move the treasury's money to a treasury of a seed nobody else
has held.

### A start on another seed halts the network {#a-start-on-another-seed-halts-the-network}

At every start after the first, a seed, passphrase or Bitcoin address type that derives another treasury than the
bound one halts that network, and only that network:

- it keeps scanning and crediting the customer addresses it handed out before;
- it issues no new customer address, pays nothing and sweeps nothing, and the merchant API refuses new addresses and
  payouts on it; payouts queued before wait until the seed returns;
- every other network runs as before, and `/readyz` stays `ready`, its `money_lanes` check naming the network to an
  `admin:metrics` key.

The console shows a red banner on Home and on the network's page with the bound treasury and the one this seed
derives, and [TreasuryBindingHalted](../alerts/recovery.md#treasurybindinghalted) pages after five minutes. The log
names the settings it read and each field that differs. Do not edit the row: it is the record of where the funds are.
The banner offers two ways on.

#### Restore the seed {#restore-the-seed}

Put the seed and passphrase that derive the bound treasury (the banner names it) back in your secret store and
recreate the api. The network runs in full again, with everything it held.

#### Start the network over with the current seed {#start-the-network-over-with-the-current-seed}

When the seed the api holds now is the one to keep, for example because the first start used a staging seed, a
security_admin presses **Start this network over with this seed** on the banner. Back up the database first. The
dialog lists what goes: the network's customer addresses, payments, payouts and sweeps, and, per asset, what the
ledger counts and what the old treasury and the old customer addresses were last read to hold. Type the network's
name exactly as the dialog shows it, the name the API's network list gives it (such as Ethereum Sepolia), and a reason.

In one transaction the door removes every row of that network but its configuration: its listed assets, its runtime
identity, the binding and its history, its confirmation, fee and sweep policies, and its address index, so no
customer address is ever issued twice. Then it records the old binding and what the old treasury was last read to
hold, binds the treasury the current seed derives, and writes an audit row naming you, your reason and how many rows
each table lost (`chain_signer_binding.start_over`). No other network loses a row. Restart the api: the network binds
its new treasury and its scanner starts from the node's head.

After it:

- Coins at the old treasury and at the old customer addresses stay where they are, and only the old seed moves them.
  Keep that seed while any are worth moving.
- Your integration creates new customer addresses on this network: the old ones are gone, and nothing credits money
  sent to them.
- A removed payout's `external_id` stays taken: a merchant's retry of it is refused, never sent.

The same door starts over a test network that was reset ([A node reset below the
checkpoint](../connect/nodes.md#node-reset)). It refuses, changing nothing, while a payout or sweep on the network is
unfinished (`payout_in_flight`: let it finish under the seed that signed it, or fail it first), when the network is
neither halted nor reset, when the typed name differs, and with `network_busy` when another write held the network's
rows: try again then. It takes `custom:treasury.rebind`, which only security_admin holds as seeded.

### A mistyped binding {#a-mistyped-binding}

A stored treasury address that fails its own checksum, written by hand, halts its network as `the bound treasury
address was mistyped when bound; no seed derives it`: no seed can fix that row. Start the network over with the
current seed from the banner, or, before the install takes any deposit, recreate the database and let the first
start bind it. Never edit the row.

## Addresses used before Fiatless {#reused-addresses}

An install that starts on a seed that handed out addresses before (a move from another system, a seed a wallet used,
a reused test phrase) hands the same addresses out again, from index 1. Fiatless checks each new customer address
once, at its network's own node, soon after it creates it: it must have had no activity before Fiatless gave it out.
[UsedBeforeFiatless](../alerts/history.md#usedbeforefiatless) says what each family reads. An address that fails is
**Used before Fiatless** on the console:

- payments sent to it after Fiatless handed it out are credited to its customer as usual;
- it is never swept automatically: what arrives stays on the address until you move it with its key;
- what it held before is nobody's in the ledger: Fiatless neither credits it nor compares it with the ledger, so no
  deposit gap opens for it. Credit nothing for it.

What to do:

1. **Before the first customer address.** Start every install on a fresh seed. If that is impossible, raise the next
   index past every index the seed used, so the install hands out none of them:

   ```sh
   fiatless raise-deposit-index -network <network_id> -index <highest used> -operator <you> \
     -reason "<where that number comes from>"
   ```

   It only raises, and it raises every network that derives from the same seed and path with it (EVM networks on one
   seed keep one counter), with an audit row for each. Find the highest used index by deriving the seed's addresses
   in order, with the paths above, and reading each one on an explorer until a long run shows nothing; wallets stop
   after 20 unused addresses, so look further.
2. **An address already handed out.** Give the customer a new address: after the raise it comes from above every used
   index. Move what reaches the old address with its key, outside Fiatless, to the treasury, and press **Count** on
   the treasury so the ledger counts what arrived. Tell the customer to send nothing more to the old address.
3. **Mind what the check cannot see.** It is sound only for keys nobody else held: an allowance granted by a signed
   permit leaves no trace on chain until it is used ([What no node shows: permits](../connect/evm-nodes.md#permits)).

## Bitcoin coins at the seed's other address types {#other-bitcoin-address-types}

Fiatless issues one Bitcoin address type, the one `BITCOIN_WALLET_ADDRESS_TYPE` names: P2TR (`m/86'`) or P2WPKH
(`m/84'`). It never issues legacy P2PKH (`1…`) or nested P2SH (`3…`) addresses, and it reads none of the seed's other
paths. Coins a previous wallet left at the seed's P2PKH addresses (`m/44'/0'/0'/0/<index>`), its nested segwit ones
(`m/49'/0'/0'/0/<index>`), or at the other of the two types Fiatless issues, are neither credited nor swept. Move them
with a wallet that derives that path to the treasury, then press **Count** on the treasury. Payouts to addresses of
every type work as usual.

`BITCOIN_WALLET_ADDRESS_TYPE` is part of the binding: changed after the first start, it derives another treasury and
halts the network as [A start on another seed halts the network](#a-start-on-another-seed-halts-the-network) says.
