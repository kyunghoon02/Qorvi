-- Indexes for exposure tracing, which looks transfers up by address from both
-- sides: as the indexed wallet, and as the counterparty of another wallet.
--
-- EVM addresses are stored in whatever case the provider returned, so both
-- indexes are on lower(address). Building them takes a write lock on the
-- table; on a large table create them by hand with CREATE INDEX CONCURRENTLY
-- first, and this file becomes a no-op.

CREATE INDEX IF NOT EXISTS idx_wallets_chain_lower_address
  ON wallets (chain, lower(address));

CREATE INDEX IF NOT EXISTS idx_transactions_counterparty_lower_observed_at
  ON transactions (counterparty_chain, lower(counterparty_address), observed_at DESC);
