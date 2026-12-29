ALTER TABLE plugin_submissions ADD COLUMN check_state TEXT NOT NULL DEFAULT '' CHECK (length(check_state) <= 32);

ALTER TABLE plugin_submissions ADD COLUMN check_code TEXT NOT NULL DEFAULT '' CHECK (length(check_code) <= 40);

ALTER TABLE plugin_submissions ADD COLUMN check_version TEXT NOT NULL DEFAULT '' CHECK (length(check_version) <= 64);

ALTER TABLE plugin_submissions ADD COLUMN check_level TEXT NOT NULL DEFAULT '' CHECK (length(check_level) <= 32);
