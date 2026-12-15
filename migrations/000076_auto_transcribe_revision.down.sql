DROP TRIGGER users_advance_auto_transcribe_revision ON users;
DROP FUNCTION advance_auto_transcribe_revision();
ALTER TABLE users DROP COLUMN auto_transcribe_revision;
