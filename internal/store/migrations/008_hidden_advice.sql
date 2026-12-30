-- The advice about settings of the server that somebody does not want to see. It comes back once it
-- is another one than state says.
CREATE TABLE hidden_advice (
    key   TEXT NOT NULL PRIMARY KEY, -- what it is about
    state TEXT NOT NULL              -- what it advised when it was hidden
) STRICT;

-- The problems that somebody has hidden on the dashboard, a row for each name of a warning. They go once the problem is
-- known to be over at any level.
CREATE TABLE hidden_problems (
    key   TEXT NOT NULL, -- one of status.Keys
    site  TEXT NOT NULL, -- its domain, or '' if it is about the server
    name  TEXT NOT NULL, -- or ''
    level TEXT NOT NULL, -- "warning" or "danger", of which none hides the other
    PRIMARY KEY (key, site, name, level)
) STRICT;
