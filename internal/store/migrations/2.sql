ALTER TABLE requests ADD COLUMN room INTEGER NOT NULL DEFAULT 0;

UPDATE requests SET room = 4096 + octet_length(method) + octet_length(path) + octet_length(event)
  + coalesce((SELECT octet_length(head) + octet_length(body) FROM contents WHERE request_id = requests.id), 0);

CREATE TABLE holdings (
  inbox_id INTEGER NOT NULL REFERENCES inboxes (id) ON DELETE CASCADE,
  signature TEXT NOT NULL,
  count INTEGER NOT NULL,
  size INTEGER NOT NULL,
  PRIMARY KEY (inbox_id, signature)
) STRICT, WITHOUT ROWID;

INSERT INTO holdings (inbox_id, signature, count, size)
  SELECT inbox_id, signature, count(*), sum(room) FROM requests GROUP BY inbox_id, signature;

CREATE TRIGGER requests_added AFTER INSERT ON requests BEGIN
  INSERT INTO holdings (inbox_id, signature, count, size) VALUES (NEW.inbox_id, NEW.signature, 1, NEW.room)
    ON CONFLICT DO UPDATE SET count = count + 1, size = size + excluded.size;
END;

CREATE TRIGGER requests_removed AFTER DELETE ON requests BEGIN
  UPDATE holdings SET count = count - 1, size = size - OLD.room WHERE inbox_id = OLD.inbox_id AND signature = OLD.signature;
END;
