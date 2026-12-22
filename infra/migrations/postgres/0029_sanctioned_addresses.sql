-- Digital currency addresses published on sanctions lists (OFAC SDN first).
--
-- One row is one address listed for one party under one asset symbol. The same
-- address can appear under two parties or two symbols, so the address alone is
-- not a key. Rows are never deleted: when a later publication drops an address
-- the row keeps its history and gets removed_at, which lets a screening result
-- say "was listed until ..." instead of silently reporting no match.
CREATE TABLE IF NOT EXISTS sanctioned_addresses (
  list_source TEXT NOT NULL,
  entity_uid TEXT NOT NULL,
  asset_symbol TEXT NOT NULL,
  -- Lookup key: lowercase for EVM addresses, as published for everything else.
  address TEXT NOT NULL,
  address_raw TEXT NOT NULL,
  address_family TEXT NOT NULL,
  entity_name TEXT NOT NULL DEFAULT '',
  entity_type TEXT NOT NULL DEFAULT '',
  programs TEXT[] NOT NULL DEFAULT '{}',
  listed_on DATE,
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  removed_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (list_source, entity_uid, asset_symbol, address),
  CONSTRAINT sanctioned_addresses_family_check CHECK (address_family IN ('evm', 'other')),
  CONSTRAINT sanctioned_addresses_address_check CHECK (address <> '')
);

-- Screening looks rows up by address only; the primary key starts with
-- list_source and cannot serve that query.
CREATE INDEX IF NOT EXISTS sanctioned_addresses_address_idx
  ON sanctioned_addresses (address);

-- One row per list: which publication is stored and when it was last checked.
CREATE TABLE IF NOT EXISTS sanctions_list_state (
  list_source TEXT PRIMARY KEY,
  published_on DATE NOT NULL,
  last_synced_at TIMESTAMPTZ NOT NULL,
  last_changed_at TIMESTAMPTZ,
  active_address_count INTEGER NOT NULL DEFAULT 0,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
