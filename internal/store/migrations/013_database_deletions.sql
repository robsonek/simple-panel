-- For the question whether a deletion of a database that has failed still matters, see dbdeletions.go: the deletions of the
-- databases of a site, those of the site, and what gives a database its user back. Nothing else is in these indexes, so
-- nothing else takes longer to write, and no other query changes its way.
CREATE INDEX database_deletions ON jobs (json_extract(payload, '$.Site'), id) WHERE op = 'db.drop';
CREATE INDEX site_deletions ON jobs (json_extract(payload, '$.Domain'), id) WHERE op = 'site.delete';
CREATE INDEX database_repairs ON audit (target, at) WHERE action IN ('db.reset_password', 'db.create');
