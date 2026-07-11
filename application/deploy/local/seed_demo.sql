-- Demo data to exercise the sweeping-session flow page (idempotent-ish: truncate first).
TRUNCATE sweeps, transactions, sweeping_sessions, wallets, wallet_meta, tokens, blockchains, chains, coins CASCADE;

-- Coin + chains + blockchains
INSERT INTO coins (id, code, name, symbol, logo_url, is_active)
VALUES ('11111111-0000-0000-0000-000000000001', 'USDT', 'Tether USD', 'USDT', 'https://cryptologos.cc/logos/tether-usdt-logo.png', true);

INSERT INTO chains (id, code, name, symbol, is_active) VALUES
  ('22222222-0000-0000-0000-00000000000a', 'TRON', 'Tron', 'TRX', true),
  ('22222222-0000-0000-0000-00000000000b', 'ETH', 'Ethereum', 'ETH', true);

INSERT INTO blockchains (id, chain_id, name, symbol, network, explorer_url) VALUES
  ('33333333-0000-0000-0000-00000000000a', '22222222-0000-0000-0000-00000000000a', 'Tron', 'TRX', 'NILE', 'https://nile.tronscan.org/#/transaction/{{tx_id}}'),
  ('33333333-0000-0000-0000-00000000000b', '22222222-0000-0000-0000-00000000000b', 'Ethereum', 'ETH', 'SEPOLIA', 'https://sepolia.etherscan.io/tx/{{tx_id}}');

INSERT INTO tokens (id, coin_id, contract_address, type, name, symbol, decimals, blockchain_id, logo_url) VALUES
  ('44444444-0000-0000-0000-00000000000a', '11111111-0000-0000-0000-000000000001', 'TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t', 'TRC20', 'Tether USD', 'USDT', 6, '33333333-0000-0000-0000-00000000000a', 'https://cryptologos.cc/logos/tether-usdt-logo.png'),
  ('44444444-0000-0000-0000-00000000000b', '11111111-0000-0000-0000-000000000001', '0xdAC17F958D2ee523a2206206994597C13D831ec7', 'ERC20', 'Tether USD', 'USDT', 6, '33333333-0000-0000-0000-00000000000b', 'https://cryptologos.cc/logos/tether-usdt-logo.png');

-- Wallet metas (destination = main wallet)
INSERT INTO wallet_meta (id, main_wallet, blockchain_id, last_index) VALUES
  ('55555555-0000-0000-0000-00000000000a', 'TMainSweepDestWalletTRONxxxxxxxxxxx', '33333333-0000-0000-0000-00000000000a', 6),
  ('55555555-0000-0000-0000-00000000000b', '0xMain00000000000000000000000000000000Dead', '33333333-0000-0000-0000-00000000000b', 4);

INSERT INTO wallets (id, address, meta_id, index, derivation_path) VALUES
  ('66666666-0000-0000-0000-00000000a001', 'TSourceWalletAlphaTRON1111111111111', '55555555-0000-0000-0000-00000000000a', 1, 'm/44''/195''/0''/0/1'),
  ('66666666-0000-0000-0000-00000000a002', 'TSourceWalletBetaTRON22222222222222', '55555555-0000-0000-0000-00000000000a', 2, 'm/44''/195''/0''/0/2'),
  ('66666666-0000-0000-0000-00000000a003', 'TSourceWalletGammaTRON3333333333333', '55555555-0000-0000-0000-00000000000a', 3, 'm/44''/195''/0''/0/3'),
  ('66666666-0000-0000-0000-00000000a004', 'TSourceWalletDeltaTRON4444444444444', '55555555-0000-0000-0000-00000000000a', 4, 'm/44''/195''/0''/0/4'),
  ('66666666-0000-0000-0000-00000000b001', '0xSourceAaa1111111111111111111111111111111', '55555555-0000-0000-0000-00000000000b', 1, 'm/44''/60''/0''/0/1'),
  ('66666666-0000-0000-0000-00000000b002', '0xSourceBbb2222222222222222222222222222222', '55555555-0000-0000-0000-00000000000b', 2, 'm/44''/60''/0''/0/2'),
  ('66666666-0000-0000-0000-00000000b003', '0xSourceCcc3333333333333333333333333333333', '55555555-0000-0000-0000-00000000000b', 3, 'm/44''/60''/0''/0/3');

-- ===== Session A: Tron (sources are recorded as debit rows; to_address = source, amount negative) =====
INSERT INTO sweeping_sessions (id, wallet_meta_id, token_id, min_amount_threshold, status, created_at) VALUES
  ('77777777-0000-0000-0000-0000000000a0', '55555555-0000-0000-0000-00000000000a', '44444444-0000-0000-0000-00000000000a', 1.0, 'COMPLETED', NOW() - INTERVAL '2 hours');

-- successful Tron sweeps (debit: negative amount on the source address)
INSERT INTO transactions (id, tx_id, type, token_id, to_address, amount, fee, created_at) VALUES
  ('a0000000-0000-0000-0000-0000000000d1', '3f8b2c9e1a4d5b6c7e8f90123456789abcdef0123456789abcdef0123456a01', 'WITHDRAW', '44444444-0000-0000-0000-00000000000a', 'TSourceWalletAlphaTRON1111111111111', -125.500000, 1.100000, NOW() - INTERVAL '119 minutes'),
  ('a0000000-0000-0000-0000-0000000000d2', '7c1d4e2f9b8a6c5d4e3f20123456789abcdef0123456789abcdef0123456a02', 'WITHDRAW', '44444444-0000-0000-0000-00000000000a', 'TSourceWalletBetaTRON22222222222222', -342.750000, 1.350000, NOW() - INTERVAL '118 minutes'),
  ('a0000000-0000-0000-0000-0000000000d3', '9e2f5a3c7d1b8e6f5a4c30123456789abcdef0123456789abcdef0123456a03', 'WITHDRAW', '44444444-0000-0000-0000-00000000000a', 'TSourceWalletGammaTRON3333333333333', -89.000000, 1.050000, NOW() - INTERVAL '117 minutes');

-- failed Tron sweep (to_address = source, amount 0, error)
INSERT INTO transactions (id, tx_id, type, token_id, to_address, amount, fee, created_at) VALUES
  ('a0000000-0000-0000-0000-0000000000f1', 'failed:a0000000-0000-0000-0000-0000000000f1', 'WITHDRAW', '44444444-0000-0000-0000-00000000000a', 'TSourceWalletDeltaTRON4444444444444', 0, 0, NOW() - INTERVAL '116 minutes');

INSERT INTO sweeps (transaction_id, sweeping_session_id, error_message, created_at) VALUES
  ('a0000000-0000-0000-0000-0000000000d1', '77777777-0000-0000-0000-0000000000a0', NULL, NOW() - INTERVAL '119 minutes'),
  ('a0000000-0000-0000-0000-0000000000d2', '77777777-0000-0000-0000-0000000000a0', NULL, NOW() - INTERVAL '118 minutes'),
  ('a0000000-0000-0000-0000-0000000000d3', '77777777-0000-0000-0000-0000000000a0', NULL, NOW() - INTERVAL '117 minutes'),
  ('a0000000-0000-0000-0000-0000000000f1', '77777777-0000-0000-0000-0000000000a0', 'insufficient TRX for sweep fees', NOW() - INTERVAL '116 minutes');

-- ===== Session B: EVM (successful sweeps record only destination = main wallet) =====
INSERT INTO sweeping_sessions (id, wallet_meta_id, token_id, min_amount_threshold, status, created_at) VALUES
  ('88888888-0000-0000-0000-0000000000b0', '55555555-0000-0000-0000-00000000000b', '44444444-0000-0000-0000-00000000000b', 0.5, 'FAILED', NOW() - INTERVAL '30 minutes');

-- successful EVM sweeps (to_address = main wallet, positive amount)
INSERT INTO transactions (id, tx_id, type, token_id, to_address, amount, fee, created_at) VALUES
  ('b0000000-0000-0000-0000-0000000000c1', '0xabc1230000000000000000000000000000000000000000000000000000000b01', 'WITHDRAW', '44444444-0000-0000-0000-00000000000b', '0xMain00000000000000000000000000000000Dead', 50.000000, 0, NOW() - INTERVAL '29 minutes'),
  ('b0000000-0000-0000-0000-0000000000c2', '0xabc4560000000000000000000000000000000000000000000000000000000b02', 'WITHDRAW', '44444444-0000-0000-0000-00000000000b', '0xMain00000000000000000000000000000000Dead', 120.250000, 0, NOW() - INTERVAL '28 minutes'),
  ('b0000000-0000-0000-0000-0000000000c3', '0xabc7890000000000000000000000000000000000000000000000000000000b03', 'WITHDRAW', '44444444-0000-0000-0000-00000000000b', '0xMain00000000000000000000000000000000Dead', 7.500000, 0, NOW() - INTERVAL '27 minutes');

-- failed EVM sweep (to_address = source, error)
INSERT INTO transactions (id, tx_id, type, token_id, to_address, amount, fee, created_at) VALUES
  ('b0000000-0000-0000-0000-0000000000f2', 'failed:b0000000-0000-0000-0000-0000000000f2', 'WITHDRAW', '44444444-0000-0000-0000-00000000000b', '0xSourceCcc3333333333333333333333333333333', 0, 0, NOW() - INTERVAL '26 minutes');

INSERT INTO sweeps (transaction_id, sweeping_session_id, error_message, created_at) VALUES
  ('b0000000-0000-0000-0000-0000000000c1', '88888888-0000-0000-0000-0000000000b0', NULL, NOW() - INTERVAL '29 minutes'),
  ('b0000000-0000-0000-0000-0000000000c2', '88888888-0000-0000-0000-0000000000b0', NULL, NOW() - INTERVAL '28 minutes'),
  ('b0000000-0000-0000-0000-0000000000c3', '88888888-0000-0000-0000-0000000000b0', NULL, NOW() - INTERVAL '27 minutes'),
  ('b0000000-0000-0000-0000-0000000000f2', '88888888-0000-0000-0000-0000000000b0', 'insufficient native balance for gas', NOW() - INTERVAL '26 minutes');
