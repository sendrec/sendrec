ALTER TABLE users ADD COLUMN auto_transcribe_revision BIGINT NOT NULL DEFAULT 0;

-- Writers from before the revision API also invalidate outstanding saves.
CREATE FUNCTION advance_auto_transcribe_revision() RETURNS trigger AS $$
BEGIN
    NEW.auto_transcribe_revision := OLD.auto_transcribe_revision + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER users_advance_auto_transcribe_revision
    BEFORE UPDATE OF auto_transcribe ON users FOR EACH ROW
    WHEN (OLD.auto_transcribe IS DISTINCT FROM NEW.auto_transcribe)
    EXECUTE FUNCTION advance_auto_transcribe_revision();
