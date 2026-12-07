-- +goose Up
-- The row triggers of 00001 stop UPDATE and DELETE, but TRUNCATE bypasses row
-- triggers. A statement level trigger closes that gap (SECURITY.md 4.9:
-- audit_log is append-only).
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_immutable();

-- +goose Down
DROP TRIGGER audit_log_no_truncate ON audit_log;
