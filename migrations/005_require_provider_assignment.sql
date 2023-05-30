-- Historical submissions keep their pinned versions. No implicit owner is
-- inferred from previous use of the environment credential.
CREATE OR REPLACE VIEW customer_routes AS
 SELECT a.customer_id,k.id AS credential_id,k.enabled,v.id AS version_id
 FROM provider_credential_assignments a
 JOIN provider_credentials k ON k.id=a.credential_id
 JOIN provider_versions v ON v.credential_id=k.id AND v.retired_at IS NULL
 WHERE a.unassigned_at IS NULL;
