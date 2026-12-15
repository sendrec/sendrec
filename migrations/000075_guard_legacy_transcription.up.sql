-- Older writers omit the video preference. Fill it before the NOT NULL check,
-- using the same creator snapshot that newer writers supply explicitly.
ALTER TABLE videos ALTER COLUMN auto_transcribe DROP DEFAULT;

CREATE FUNCTION snapshot_video_auto_transcribe() RETURNS trigger AS $$
BEGIN
    SELECT auto_transcribe INTO STRICT NEW.auto_transcribe FROM users WHERE id = NEW.user_id;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER videos_snapshot_auto_transcribe
    BEFORE INSERT ON videos FOR EACH ROW WHEN (NEW.auto_transcribe IS NULL)
    EXECUTE FUNCTION snapshot_video_auto_transcribe();

-- Since migration 74 the manual endpoint sets transcription_language and
-- transcript_status together, even when keeping the current language. UPDATE OF
-- recognizes that intent even when the value is unchanged. The numbered BEFORE
-- triggers run in name order; the marker never reaches storage or a worker.
CREATE FUNCTION mark_manual_transcription() RETURNS trigger AS $$
BEGIN
    NEW.transcript_status := 'manual_pending';
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER videos_transcription_01_manual
    BEFORE UPDATE OF transcription_language ON videos FOR EACH ROW
    WHEN (NOT NEW.auto_transcribe AND NEW.transcript_status = 'pending')
    EXECUTE FUNCTION mark_manual_transcription();

CREATE FUNCTION guard_video_transcription() RETURNS trigger AS $$
BEGIN
    IF NEW.media_version <> OLD.media_version THEN
        -- An old editor invalidated the previous media and asked to requeue.
        NEW.transcript_status := 'none';
    ELSIF NEW.transcript_status = 'manual_pending' THEN
        NEW.transcript_status := 'pending';
    ELSIF OLD.transcript_status = 'processing' AND OLD.transcript_started_at IS NOT NULL
          AND NEW.transcript_started_at IS NULL THEN
        -- Stuck-job recovery can retry a request for the same media.
        RETURN NEW;
    ELSE
        NEW.transcript_status := OLD.transcript_status;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER videos_transcription_02_guard
    BEFORE UPDATE OF transcript_status, transcription_language ON videos FOR EACH ROW
    WHEN (NOT NEW.auto_transcribe AND NEW.transcript_status IN ('pending', 'manual_pending'))
    EXECUTE FUNCTION guard_video_transcription();
