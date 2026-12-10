-- @migration sequence=1 name=create_widgets schema_major=1 tables=widgets
-- @rollback: DROP TABLE IF EXISTS widgets;
CREATE TABLE IF NOT EXISTS widgets (
    id   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name TEXT NOT NULL
);
