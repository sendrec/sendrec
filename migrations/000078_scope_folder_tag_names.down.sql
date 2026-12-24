-- Resolve names reused across libraries before downgrading. Never rename or delete user data here.
ALTER TABLE folders
    DROP CONSTRAINT folders_creator_library_name_key,
    ADD CONSTRAINT folders_user_id_name_key UNIQUE (user_id, name);

ALTER TABLE tags
    DROP CONSTRAINT tags_creator_library_name_key,
    ADD CONSTRAINT tags_user_id_name_key UNIQUE (user_id, name);
