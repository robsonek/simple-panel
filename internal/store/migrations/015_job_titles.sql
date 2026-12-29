-- The title of a job as a text of the pages, with its key and its values in JSON, from which each page writes it in its own
-- language. It is '' for a job that has only the English title, such as one from before this column.
ALTER TABLE jobs ADD COLUMN title_text TEXT NOT NULL DEFAULT '';
