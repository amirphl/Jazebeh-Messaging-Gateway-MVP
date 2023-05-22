-- Executed only when PostgreSQL initializes a new volume.
\getenv app_password APP_DB_PASSWORD
SELECT format('CREATE ROLE jazebeh_app LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD %L', :'app_password') \gexec
SELECT format('ALTER DATABASE %I OWNER TO jazebeh_app', current_database()) \gexec
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE, CREATE ON SCHEMA public TO jazebeh_app;
