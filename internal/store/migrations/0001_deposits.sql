-- +goose Up

-- One row per (sender, pubkey): the sender's first deposit of that pubkey.
-- Later deposits of the same pubkey by the same sender are not stored.
CREATE TABLE deposits (
  block_number    bigint  NOT NULL,
  log_index       integer NOT NULL,
  tx_hash         bytea   NOT NULL CHECK (length(tx_hash) = 32),  -- to trace a row to the chain
  from_address    bytea   NOT NULL CHECK (length(from_address) = 20),
  pubkey          bytea   NOT NULL CHECK (length(pubkey) = 48),
  valid_signature boolean NOT NULL,
  PRIMARY KEY (block_number, log_index),
  -- Keeps only the first deposit: blocks are inserted in ascending order
  -- with ON CONFLICT DO NOTHING.
  CONSTRAINT deposits_sender_pubkey_uq UNIQUE (from_address, pubkey)
);

-- validator/eth1/{address}: the sender's pubkeys in first-deposit order,
-- paginated. Index-only scan; the table itself is never read.
CREATE INDEX deposits_sender_order_idx
  ON deposits (from_address, block_number, log_index)
  INCLUDE (pubkey, valid_signature);

-- Single row: how far the index has been built, and for which chain.
CREATE TABLE deposit_cursor (
  id               boolean     PRIMARY KEY DEFAULT true CHECK (id),
  chain_id         bigint      NOT NULL,
  contract_address bytea       NOT NULL CHECK (length(contract_address) = 20),
  block_number     bigint      NOT NULL,  -- every block up to here is indexed
  block_hash       bytea       NOT NULL CHECK (length(block_hash) = 32),
  block_ts         bigint      NOT NULL,  -- unix seconds, of block_number
  updated_at       timestamptz NOT NULL DEFAULT now()
);
