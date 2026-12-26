CREATE TABLE inboxes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  provider TEXT NOT NULL DEFAULT '',
  secrets TEXT NOT NULL DEFAULT '[]',
  endpoint TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  deleted INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE requests (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  uid TEXT NOT NULL UNIQUE,
  inbox_id INTEGER NOT NULL REFERENCES inboxes (id) ON DELETE CASCADE,
  received_at INTEGER NOT NULL,
  sender TEXT NOT NULL,
  method TEXT NOT NULL,
  path TEXT NOT NULL,
  size INTEGER NOT NULL,
  signature TEXT NOT NULL,
  event TEXT NOT NULL DEFAULT '',
  repeats INTEGER REFERENCES requests (id) ON DELETE SET NULL,
  tick INTEGER NOT NULL
) STRICT;

CREATE INDEX requests_inbox ON requests (inbox_id, id);
CREATE INDEX requests_tick ON requests (tick);
CREATE INDEX requests_event ON requests (inbox_id, event) WHERE event <> '' AND signature = 'valid';
CREATE INDEX requests_repeats ON requests (repeats) WHERE repeats IS NOT NULL;
CREATE INDEX requests_signature ON requests (inbox_id, id) WHERE signature NOT IN ('valid', 'unchecked');

CREATE TABLE contents (
  request_id INTEGER PRIMARY KEY REFERENCES requests (id) ON DELETE CASCADE,
  head BLOB NOT NULL,
  body BLOB NOT NULL
) STRICT;

CREATE TABLE targets (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  inbox_id INTEGER NOT NULL REFERENCES inboxes (id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  kind TEXT NOT NULL,
  url TEXT NOT NULL DEFAULT '',
  token_hash BLOB UNIQUE,
  internal INTEGER NOT NULL DEFAULT 0,
  pass_path INTEGER NOT NULL DEFAULT 0,
  keep_order INTEGER NOT NULL DEFAULT 0,
  skip_repeats INTEGER NOT NULL DEFAULT 0,
  paused INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  last_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  deleted INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE INDEX targets_inbox ON targets (inbox_id);

CREATE TABLE deliveries (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  request_id INTEGER NOT NULL REFERENCES requests (id) ON DELETE CASCADE,
  target_id INTEGER NOT NULL REFERENCES targets (id) ON DELETE CASCADE,
  state TEXT NOT NULL,
  current INTEGER NOT NULL DEFAULT 1,
  replay INTEGER NOT NULL DEFAULT 0,
  tries INTEGER NOT NULL DEFAULT 0,
  next_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
) STRICT;

CREATE INDEX deliveries_request ON deliveries (request_id, target_id);
CREATE INDEX deliveries_waiting ON deliveries (target_id, id) WHERE state = 'waiting';
CREATE INDEX deliveries_due ON deliveries (target_id, next_at) WHERE state = 'waiting';
CREATE INDEX deliveries_failed ON deliveries (target_id, request_id) WHERE state = 'failed' AND current = 1;
CREATE INDEX deliveries_open ON deliveries (request_id) WHERE state = 'waiting';

CREATE TABLE attempts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  delivery_id INTEGER NOT NULL REFERENCES deliveries (id) ON DELETE CASCADE,
  started_at INTEGER NOT NULL,
  duration INTEGER NOT NULL,
  status INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  answer BLOB NOT NULL
) STRICT;

CREATE INDEX attempts_delivery ON attempts (delivery_id);

CREATE TABLE refusals (
  inbox_id INTEGER NOT NULL REFERENCES inboxes (id) ON DELETE CASCADE,
  reason TEXT NOT NULL,
  count INTEGER NOT NULL,
  last_at INTEGER NOT NULL,
  PRIMARY KEY (inbox_id, reason)
) STRICT, WITHOUT ROWID;

CREATE TABLE account (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  password TEXT NOT NULL
) STRICT;

CREATE TABLE sessions (
  hash BLOB PRIMARY KEY,
  created_at INTEGER NOT NULL,
  seen_at INTEGER NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE clock (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  tick INTEGER NOT NULL,
  wall INTEGER NOT NULL
) STRICT;

INSERT INTO clock (id, tick, wall) VALUES (1, 0, 0);
