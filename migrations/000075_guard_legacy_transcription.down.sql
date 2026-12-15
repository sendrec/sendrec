DROP TRIGGER videos_transcription_02_guard ON videos;
DROP FUNCTION guard_video_transcription();
DROP TRIGGER videos_transcription_01_manual ON videos;
DROP FUNCTION mark_manual_transcription();
DROP TRIGGER videos_snapshot_auto_transcribe ON videos;
DROP FUNCTION snapshot_video_auto_transcribe();
ALTER TABLE videos ALTER COLUMN auto_transcribe SET DEFAULT true;
