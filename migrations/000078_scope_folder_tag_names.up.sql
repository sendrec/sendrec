-- NULL identifies the personal library, where duplicate names must still conflict.
ALTER TABLE folders
    DROP CONSTRAINT folders_user_id_name_key,
    ADD CONSTRAINT folders_creator_library_name_key UNIQUE NULLS NOT DISTINCT (user_id, organization_id, name);

ALTER TABLE tags
    DROP CONSTRAINT tags_user_id_name_key,
    ADD CONSTRAINT tags_creator_library_name_key UNIQUE NULLS NOT DISTINCT (user_id, organization_id, name);
