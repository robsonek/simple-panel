-- The tag of the language in which an account has the panel, such as pl, or '' for the one that the browser asks for. A tag that
-- the panel does not have counts as '' as well, so another version may have other languages.
ALTER TABLE users ADD COLUMN language TEXT NOT NULL DEFAULT '';
