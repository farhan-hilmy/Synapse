-- Logical separation of Synapse's data (ARCHITECTURE.md §2, decision D5).
-- Tables are added by the migrations of the features that use them.
CREATE SCHEMA IF NOT EXISTS core;    -- configuration: projects, keys, connections, routes
CREATE SCHEMA IF NOT EXISTS msg;     -- messages: events and their deliveries
CREATE SCHEMA IF NOT EXISTS ops;     -- operational logs: delivery attempts, poll runs
CREATE SCHEMA IF NOT EXISTS report;  -- exports and artifacts
