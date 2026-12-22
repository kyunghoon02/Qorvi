-- The latest sanctions risk assessment of each watchlisted address, written by
-- the risk scan worker.
--
-- The scan compares each new assessment with the row stored here to decide
-- whether it is news. revision counts the changes worth an alert (the level
-- went up, or a sanctioned address appeared). Alerts are deduplicated on it,
-- so running the scan again does not send the same alert again.
CREATE TABLE IF NOT EXISTS sanctions_risk_assessments (
  chain TEXT NOT NULL,
  -- Lowercase for EVM addresses, matching sanctioned_addresses.address.
  address TEXT NOT NULL,
  level TEXT NOT NULL,
  -- "<side>:<sanctioned address>" for every reason, sorted.
  reason_keys TEXT[] NOT NULL DEFAULT '{}',
  -- The reasons in compact form, for reading the row without re-running a trace.
  reasons JSONB NOT NULL DEFAULT '[]'::jsonb,
  -- True when a limit cut the trace short.
  incomplete BOOLEAN NOT NULL DEFAULT false,
  revision INTEGER NOT NULL DEFAULT 0,
  -- The publication of the list the assessment was made against.
  list_published_on DATE NOT NULL,
  assessed_at TIMESTAMPTZ NOT NULL,
  level_changed_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (chain, address),
  CONSTRAINT sanctions_risk_assessments_level_check
    CHECK (level IN ('none', 'low', 'medium', 'high', 'critical')),
  CONSTRAINT sanctions_risk_assessments_revision_check CHECK (revision >= 0)
);
