-- A poll that worked but may have missed items in a busy list. ARCHITECTURE.md §6.
ALTER TABLE ops.poll_runs ADD COLUMN warning text;
