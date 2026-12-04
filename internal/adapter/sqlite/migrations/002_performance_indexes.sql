CREATE INDEX IF NOT EXISTS idx_photos_status_views_taken
    ON photos(status, view_count, taken_at_unix DESC, id ASC);

CREATE INDEX IF NOT EXISTS idx_photos_status_taken
    ON photos(status, taken_at_unix DESC, id ASC);

CREATE INDEX IF NOT EXISTS idx_photos_status_folder
    ON photos(status, folder_path);

CREATE INDEX IF NOT EXISTS idx_photo_files_photo_status_fmt
    ON photo_files(photo_id, status, format);

CREATE INDEX IF NOT EXISTS idx_photo_files_status_hash
    ON photo_files(status, content_hash);

CREATE INDEX IF NOT EXISTS idx_photo_files_status_format
    ON photo_files(status, format);
