-- The advice about settings of the server that somebody does not want to see. It comes back once it
-- is another one than state says.
CREATE TABLE hidden_advice (
    key   TEXT NOT NULL PRIMARY KEY, -- what it is about
    state TEXT NOT NULL              -- what it advised when it was hidden
) STRICT;
