.PHONY: migrate-up migrate-down migrate-force sync-runtime-password seed seed-legacy-terminology import-terminology import-masterdata import-growth-curve import-demo import bootstrap-platform-admin test test-integration lint fmt run dev sqlc-generate swag-generate

migrate-up:
	set -a && . ./.env && set +a && $$(go env GOPATH)/bin/migrate -path migrations -database "$$DATABASE_URL" up

migrate-down:
	set -a && . ./.env && set +a && $$(go env GOPATH)/bin/migrate -path migrations -database "$$DATABASE_URL" down 1

migrate-force:
	set -a && . ./.env && set +a && $$(go env GOPATH)/bin/migrate -path migrations -database "$$DATABASE_URL" force $(VERSION)

# app_runtime's password can't be set via migration (golang-migrate has no :var
# substitution) — run this once after migrate-up, and again whenever APP_RUNTIME_PASSWORD
# in .env changes, to sync the actual DB role password to it.
sync-runtime-password:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -v app_runtime_password="$$APP_RUNTIME_PASSWORD" -f scripts/sync_app_runtime_password.sql

seed:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -v nik_key="'$$NIK_ENCRYPTION_KEY'" -f seed/001_core_seed.sql

import-terminology:
	set -a && . ./.env && set +a && go run ./cmd/import-terminology $(ARGS)

seed-legacy-terminology:
	set -a && . ./.env && set +a && gunzip -c data-import/legacy-master-terminology.sql.gz | psql "$$DATABASE_URL" && psql "$$DATABASE_URL" -f seed/002_legacy_terminology_cleanup.sql

import-masterdata:
	set -a && . ./.env && set +a && go run ./cmd/import-masterdata $(ARGS)

# CSV kurva WHO (data-import/growth-curve/*.csv) -> ref.growth_curve.
# Validasi tanpa DB: make import-growth-curve ARGS="--dry-run"
import-growth-curve:
	set -a && . ./.env && set +a && go run ./cmd/import-growth-curve --dir data-import/growth-curve $(ARGS)

# Data demo dashboard Gizi G3 (dev/seed-gizi-demo.sql) — DEV ONLY, idempoten.
import-demo:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -f dev/seed-gizi-demo.sql

# Alias singkat: make import == make import-demo.
import: import-demo

# Diagnostik data demo G3: distribusi antropometri DEMO per merchant.
check-demo:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -At -c "SELECT 'merchant: ' || m.id::text || ' | ' || m.name || ' anthro_demo=' || count(a.id) FROM core.merchant m LEFT JOIN clinical.anthropometry a ON a.merchant_id = m.id AND a.person_id IN (SELECT id FROM core.person WHERE full_name LIKE 'DEMO Gizi%') WHERE m.deleted_at IS NULL GROUP BY m.id, m.name ORDER BY 1 DESC;"

# Distribusi SEMUA antropometri per merchant (cek merchant sesi UI).
check-merchant:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -At -c "SELECT 'merchant: ' || m.id::text || ' | ' || m.name || ' anthro_total=' || count(a.id) FROM core.merchant m LEFT JOIN clinical.anthropometry a ON a.merchant_id = m.id WHERE m.deleted_at IS NULL GROUP BY m.id, m.name ORDER BY 1 DESC;"

# Query ekuivalen population pada merchant Kalinjuhang (diagnostik demo).
check-demo2:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -At -c "SELECT count(*) AS persons, count(*) FILTER (WHERE t.age_days <= 1825) AS balita, count(*) FILTER (WHERE t.status ? 'tbu') AS ada_tbu FROM (SELECT DISTINCT ON (a.person_id) a.person_id, a.status, a.age_days FROM clinical.anthropometry a JOIN core.person p ON p.id = a.person_id WHERE a.merchant_id = '00000000-0000-0000-0001-000000000002'::uuid AND a.measured_at >= now() - interval '12 months' AND a.measured_at < now() + interval '1 day' ORDER BY a.person_id, a.measured_at DESC) t;"

# Diagnostik wilayah G3: katalog Kemendagri + penugasan desa person DEMO.
check-region:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -At \
	  -c "SELECT 'kemendagri_concept: ' || count(*) FROM terminology.concept c JOIN terminology.code_system cs ON cs.id = c.code_system_id WHERE cs.system_uri LIKE '%kemendagri%';" \
	  -c "SELECT 'desa_aktif: ' || count(*) FROM terminology.concept c JOIN terminology.code_system cs ON cs.id = c.code_system_id WHERE cs.system_uri LIKE '%kemendagri%' AND c.is_active AND c.code LIKE '__.__.__.____';" \
	  -c "SELECT DISTINCT 'system_uri: ' || cs.system_uri FROM terminology.code_system cs WHERE cs.system_uri LIKE '%kemendagri%' LIMIT 3;" \
	  -c "SELECT 'demo_balita_dgn_desa: ' || count(*) FILTER (WHERE region_village_concept_id IS NOT NULL) || ' / ' || count(*) FROM core.person WHERE full_name LIKE 'DEMO Gizi Balita%';" \
	  -c "SELECT 'demo_bumil_dgn_desa: ' || count(*) FILTER (WHERE region_village_concept_id IS NOT NULL) || ' / ' || count(*) FROM core.person WHERE full_name LIKE 'DEMO Gizi Bumil%';"

# Breakdown kecamatan ekuivalen ListGiziRegionBreakdown pada merchant demo.
check-region2:
	set -a && . ./.env && set +a && psql "$$DATABASE_URL" -At -c "WITH latest AS (SELECT DISTINCT ON (a.person_id) a.person_id, v.code AS village_code FROM clinical.anthropometry a JOIN core.person p ON p.id = a.person_id LEFT JOIN terminology.concept v ON v.id = p.region_village_concept_id WHERE a.merchant_id = '01a149ff-2796-77ab-a95b-ba710ff7f143'::uuid AND a.measured_at >= now() - interval '12 months' AND a.measured_at < now() + interval '1 day' ORDER BY a.person_id, a.measured_at DESC), anc AS (SELECT CASE WHEN l.village_code IS NULL THEN NULL ELSE array_to_string((string_to_array(l.village_code,'.'))[1:3],'.') END::text AS region_code FROM latest l), agg AS (SELECT COALESCE(a.region_code,'')::text AS region_code, count(*) AS n FROM anc a GROUP BY 1) SELECT COALESCE(NULLIF(g.region_code,''),'(unmapped)') || ' | ' || COALESCE(c.display,'?') || ' | ' || g.n FROM agg g LEFT JOIN terminology.concept c ON c.code = g.region_code ORDER BY g.n DESC;"

bootstrap-platform-admin:
	set -a && . ./.env && set +a && go run ./cmd/bootstrap-platform-admin

test:
	go test ./... -short

test-integration:
	docker build -t nexqia-api-postgres-test:latest .docker/postgres-test
	go test ./... -tags=integration

lint:
	golangci-lint run

fmt:
	golangci-lint fmt

run:
	go run ./cmd/api

dev:
	$$(go env GOPATH)/bin/air

sqlc-generate:
	go tool sqlc generate

swag-generate:
	go tool swag init -g cmd/api/main.go -o docs
