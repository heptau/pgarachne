# Sourced by the postgres image's entrypoint during first-time initdb
# (mounted by docker-compose.test.yml). Rejects every connection made AS a
# member of pgarachne_passkey_only — the "password blocked" setup documented
# on the passkeys page. The role itself is created later by setup_test_db.sh
# (pg_hba.conf resolves +group at connection time).
#
# The gateway's service role must be exempted FIRST: it is granted every user
# role (GRANT alice TO pgarachne), so it is an indirect member of the group
# and `+group` would match it too. First matching line wins.
{
  echo "host  all  pgarachne  all  scram-sha-256"
  echo "local all  pgarachne       scram-sha-256"
  echo "host  all  +pgarachne_passkey_only  all  reject"
  echo "local all  +pgarachne_passkey_only       reject"
  cat "$PGDATA/pg_hba.conf"
} > "$PGDATA/pg_hba.conf.new"
cat "$PGDATA/pg_hba.conf.new" > "$PGDATA/pg_hba.conf"
rm -f "$PGDATA/pg_hba.conf.new"
