// internal/server/clinical_form.go
// CPPT Fase 1 (spec 2026-10-21-cppt-rajal-fase1-design §5, §9): clinical form
// template resolution and draft entry CRUD with soft validation. Sign/lock/
// addendum/counter-sign live in clinical_form_sign.go (plan A Task 3).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
	"github.com/yogisaka/nexqia-api/internal/storage"
)

// Clinical module permissions (migration 000089; pattern queue.go).
const (
	PermClinicalRecordView        = "clinical.record.view"
	PermClinicalRecordWrite       = "clinical.record.write"
	PermClinicalRecordCountersign = "clinical.record.countersign"
	PermClinicalNutritionWrite    = "clinical.nutrition.write"
	// PermClinicalMidwiferyWrite — migration 000109 (kebidanan F1; view
	// memakai PermClinicalRecordView existing — persis pola gizi).
	PermClinicalMidwiferyWrite = "clinical.midwifery.write"
	// PermMasterFoodCatalogView — migration 000112 (gizi G2; katalog pangan
	// TKPI + harga item, plan 2026-11-28-gizi-stunting-g2 Task 2).
	PermMasterFoodCatalogView = "master.food_catalog.view"
)

func RegisterClinicalRoutes(rg *gin.RouterGroup, store storage.ObjectStorage) {
	rg.GET("/clinical/form-templates", ListClinicalFormTemplatesHandler)
	rg.POST("/clinical/forms", CreateClinicalFormHandler)
	rg.GET("/clinical/forms", AccessLog("clinical_form", "list", ""), ListClinicalFormsHandler)
	rg.GET("/clinical/forms/:id", AccessLog("clinical_form", "view", "id"), GetClinicalFormHandler)
	rg.GET("/clinical/forms/:id/print-payload", AccessLog("clinical_form", "print", "id"), PrintClinicalFormPayloadHandler)
	rg.PATCH("/clinical/forms/:id", UpdateClinicalFormHandler)
	rg.DELETE("/clinical/forms/:id", DeleteClinicalFormHandler)
	// Sign/counter-sign/addendum (plan A Task 3, spec §9:184-186).
	RegisterClinicalSignRoutes(rg)
	// Diet catalog + nutrition orders (plan B Task 1).
	RegisterClinicalNutritionRoutes(rg)
	// Composed timeline per admission (plan B Task 2). Registered here because
	// server.go is outside the task's Files list; gin allows the static child
	// /admissions/:id/clinical-timeline next to /admissions/:id.
	rg.GET("/admissions/:id/clinical-timeline", AccessLog("clinical_form", "view", "id"), GetClinicalTimelineHandler)
	// Board sheet preview (fase 2a plan Task 2, spec §API-2) — small read
	// model per admission, same guard shape as the timeline.
	rg.GET("/admissions/:id/clinical-preview", AccessLog("clinical_form", "view", "id"), GetClinicalBoardPreviewHandler)
	// Daily completeness board (plan B Task 3, spec §11) — pure read.
	rg.GET("/clinical/completeness", AccessLog("clinical_form", "view", ""), GetClinicalCompletenessHandler)
	// Gizi: antropometri + episode + guard profil (plan 2026-11-13-gizi chunk 1 Task 3).
	RegisterGiziCareRoutes(rg)
	// Gizi: series growth KMS + band bumil (plan 2026-11-13-gizi chunk 3 Task 1).
	RegisterGrowthSeriesRoutes(rg)
	// Kebidanan: episode kehamilan (plan 2026-11-22-kebidanan-anc-f1 Task 2).
	RegisterKebidananCareRoutes(rg)
	// Imunisasi anak per jenjang (plan 2026-11-24-anak-a2-imunisasi Task 2).
	RegisterImunisasiRoutes(rg)
	// Tindakan prosedur inti + gate consent + material/finding/foto Task 3
	// (plan 2026-12-03-cppt-tindakan-consent-api Task 2–3).
	RegisterProcedureRoutes(rg, store)
	// Gizi G2: katalog pangan TKPI list + detail (plan 2026-11-28 Task 2).
	RegisterGiziCatalogRoutes(rg)
}

type clinicalSectionOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// clinicalRepeatableFieldDef is one column of a repeatable section (spec
// 2026-11-04-cppt-2a-soap-editor-design §4: alergi rows).
type clinicalRepeatableFieldDef struct {
	Key     string                  `json:"key"`
	Label   string                  `json:"label"`
	Type    string                  `json:"type"`
	Options []clinicalSectionOption `json:"options"`
	// Figures is the canvas_marks whitelist (spec 2026-11-20 §3.2: template v5
	// nyeri marks figures ["a1","a2b"]).
	Figures []string `json:"figures,omitempty"`
}

// clinicalCalcDef is the declarative recompute metadata of a calc section
// (spec §1 A2, pattern MST): formula "gcs" reads select section keys,
// "imt" reads "<section>.<field>" paths (objective.weight_kg/height_cm).
type clinicalCalcDef struct {
	Formula string   `json:"formula"`
	Inputs  []string `json:"inputs"`
}

// clinicalSectionDef mirrors one entry of core.template_clinical_form.sections
// (spec §5: {"sections":[{"key","label","kind","soft_required"?,"options"?}]}).
type clinicalSectionDef struct {
	Key          string                       `json:"key"`
	Label        string                       `json:"label"`
	Kind         string                       `json:"kind"`
	SoftRequired bool                         `json:"soft_required"`
	Options      []clinicalSectionOption      `json:"options"`
	Fields       []clinicalRepeatableFieldDef `json:"fields"`
	Calc         *clinicalCalcDef             `json:"calc"`
}

type clinicalSectionsDef struct {
	Sections []clinicalSectionDef `json:"sections"`
}

// clinicalSectionKinds are the kinds the server validates in v1 (spec §5);
// any other kind in template data is rejected instead of silently ignored.
var clinicalSectionKinds = map[string]bool{
	"textarea": true, "text": true, "number": true, "select": true,
	"vitals": true, "diagnosis": true, "date": true,
	"repeatable": true, "calc": true,
	// Gizi ADIME (plan 2026-11-15-gizi-dewasa-4-adime-pes Task 2):
	// multiselect = JSON array of non-empty strings; dengan options di
	// template → tiap string wajib anggota options, tanpa options → bebas.
	"multiselect": true,
	// Consent per-topik (plan 2026-12-04-cppt-tindakan-revisi-api Task 5, spec
	// §4.5/§5.1b/§6.4): split = pilihan tunggal (nilai ∈ options[].value;
	// template tanpa ≥2 opsi ditolak), datetime = RFC3339, statement = blok
	// teks tetap dari template (tidak divalidasi).
	"split": true, "datetime": true, "statement": true,
	// Consent ttd (plan 2026-12-03-cppt-tindakan-consent-api Task 4, spec
	// §5.1/§5.5): signature = {strokes:[MarkingStroke], name, at} — kanvas
	// boleh kosong saat draft; kelengkapan ttd dipaksa guard saksi saat sign.
	"signature": true,
	// SOAP v3 kinds (spec 2026-11-10-cppt-pemeriksaan-v3 §Kontrak data).
	"radio_conditional": true, "antropometri": true, "physical_exam": true,
	"consciousness": true, "rtl": true, "rekomendasi": true,
	// readonly = BUKAN input user (revisi plan 2026-11-18-anak-a1-1-be
	// titik 4): FE merender read-only; nilai dari server/template — template
	// ases_gizi_stamp (000105) memuat stamp_step3_sumber/stamp_total.
	"readonly": true,
}

// resolveClinicalFormTemplate picks the active clinical_form template for
// formType with scope priority merchant > company > platform (spec §9:178).
func resolveClinicalFormTemplate(ctx context.Context, q *sqlcgen.Queries, companyID, merchantID pgtype.UUID, formType string) (sqlcgen.ListClinicalFormTemplatesRow, bool, error) {
	rows, err := q.ListClinicalFormTemplates(ctx, sqlcgen.ListClinicalFormTemplatesParams{CompanyID: companyID, MerchantID: merchantID})
	if err != nil {
		return sqlcgen.ListClinicalFormTemplatesRow{}, false, err
	}
	scopeRank := map[string]int{"platform": 1, "company": 2, "merchant": 3}
	var best sqlcgen.ListClinicalFormTemplatesRow
	found := false
	for _, r := range rows {
		if r.FormType != formType {
			continue
		}
		if !found || scopeRank[r.Scope] > scopeRank[best.Scope] {
			best, found = r, true
		}
	}
	return best, found, nil
}

// clinicalWritePerm maps a form category to its write permission (spec §9:179):
// gizi forms — and the gizi-only assessment skrining — need
// clinical.nutrition.write, everything else clinical.record.write.
func clinicalWritePerm(formType, category string) string {
	if category == "gizi" || formType == "ases_gizi_skrining" {
		return PermClinicalNutritionWrite
	}
	return PermClinicalRecordWrite
}

func clinicalIsGiziForm(formType, category string) bool {
	return category == "gizi" || formType == "ases_gizi_skrining"
}

// clinicalUserHasPerm reports whether the caller's active role holds code at
// merchantID — used for read-path filtering where a 403 is not wanted.
func clinicalUserHasPerm(c *gin.Context, q *sqlcgen.Queries, merchantID pgtype.UUID, code string) bool {
	roleID, err := effectiveRoleID(c, q, AuthUserID(c), merchantID)
	if err != nil || !roleID.Valid {
		return false
	}
	has, err := q.UserHasPermission(c.Request.Context(), sqlcgen.UserHasPermissionParams{
		UserID: AuthUserID(c), MerchantID: merchantID, Code: code, RoleID: roleID,
	})
	return err == nil && has
}

func clinicalInvalidSection(c *gin.Context, key string) {
	c.JSON(http.StatusBadRequest, gin.H{"error": "invalid value for section '" + key + "'"})
}

// clinicalValidateGiziPemicuBumil — validator rentang/konsistensi form
// ases_gizi_pemicu_bumil (plan 2026-11-16-gizi-maternal-1-be-hook Task 3,
// spec §5): minimal 1 dari lila_cm/hb_gdl wajib; rentang lila (0;60],
// hb [1;25], mgg [1;45]; interpretasi_pemicu HANYA bila dikirim harus
// ∈ {rendah,sedang,tinggi} dan sama dengan hitungan server (rule Task 2,
// parseGiziPemicuBumilResult + mst_berisiko episode nsr terbaru — pola
// persistGiziPemicuBumilResult). Form lain lolos tanpa cek.
func clinicalValidateGiziPemicuBumil(c *gin.Context, formType string, admissionID pgtype.UUID, formData json.RawMessage) bool {
	if formType != "ases_gizi_pemicu_bumil" {
		return true
	}
	var payload struct {
		Sections map[string]json.RawMessage `json:"sections"`
	}
	_ = json.Unmarshal(formData, &payload) // bentuk sudah lolos validateClinicalFormData
	lila := giziPemicuBumilSectionNum(payload.Sections, "lila_cm")
	hb := giziPemicuBumilSectionNum(payload.Sections, "hb_gdl")
	mgg := giziPemicuBumilSectionNum(payload.Sections, "mgg")
	if lila == nil && hb == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "lengkapi indikator yang belum ada sebelum menyimpan"})
		return false
	}
	if (lila != nil && (*lila <= 0 || *lila > 60)) ||
		(hb != nil && (*hb < 1 || *hb > 25)) ||
		(mgg != nil && (*mgg < 1 || *mgg > 45)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "nilai pemicu di luar rentang wajar (cek satuan)"})
		return false
	}
	var interp string
	if raw, ok := payload.Sections["interpretasi_pemicu"]; ok && !clinicalSectionEmpty(raw) {
		_ = json.Unmarshal(raw, &interp)
	}
	if interp == "" {
		return true
	}
	res, _ := parseGiziPemicuBumilResult(formType, formData)
	q := sqlcgen.New(TxFromContext(c))
	screen, err := q.ListLatestNutritionScreeningByAdmission(c.Request.Context(), admissionID)
	if err != nil {
		respondInternalError(c, err)
		return false
	}
	mstBerisiko := false
	for _, r := range screen {
		if r.Instrument == "mst" && r.Score >= 2 {
			mstBerisiko = true
		}
	}
	score := b2i(res.Kek) + b2i(res.Anemia) + b2i(mstBerisiko)
	want := "rendah"
	switch {
	case score >= 2 || res.Gradasi == "sedang" || res.Gradasi == "berat" || (res.Kek && res.Anemia):
		want = "tinggi"
	case score == 1:
		want = "sedang"
	}
	if want != interp {
		c.JSON(http.StatusBadRequest, gin.H{"error": "stratifikasi pemicu tidak konsisten"})
		return false
	}
	return true
}

// clinicalSectionEmpty reports a JSON value as "kosong" (null, empty string,
// empty object/array) — empty sections never block saving (user decision 7).
func clinicalSectionEmpty(raw json.RawMessage) bool {
	s := string(raw)
	return s == "" || s == "null" || s == `""` || s == "{}" || s == "[]"
}

// validateClinicalFormData enforces spec §5.2 against the pinned template
// sections: exact key set, per-kind value types, physiological vitals range,
// MST score consistency. Soft warnings (empty sections) are returned without
// failing; validation failures write the 400 and return false. birthDate
// (DOB person dari admission) dibawa untuk gate imt_kategori per usia —
// invalid (DOB kosong) = gate di-skip (plan 2026-11-18-anak-a1-1-be Task 2).
func validateClinicalFormData(c *gin.Context, formType string, defs clinicalSectionsDef, raw json.RawMessage, birthDate pgtype.Date) ([]string, bool) {
	warnings := []string{}
	byKey := make(map[string]clinicalSectionDef, len(defs.Sections))
	for _, d := range defs.Sections {
		if !clinicalSectionKinds[d.Kind] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported section kind: " + d.Kind})
			return nil, false
		}
		// A calc section without recompute metadata is a malformed template —
		// reject the shape instead of silently skipping validation (spec §6.3).
		if d.Kind == "calc" && (d.Calc == nil || d.Calc.Formula == "" || len(d.Calc.Inputs) == 0) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported section kind: calc"})
			return nil, false
		}
		// split tanpa ≥2 opsi = template rusak — tolak bentuknya, jangan
		// diam-diam lolos (pola calc; plan Task 5, spec §6.4).
		if d.Kind == "split" && len(d.Options) < 2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported section kind: split"})
			return nil, false
		}
		byKey[d.Key] = d
	}
	var payload struct {
		Sections map[string]json.RawMessage `json:"sections"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid form_data"})
			return nil, false
		}
	}
	for key := range payload.Sections {
		if _, ok := byKey[key]; !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "unknown section key: " + key})
			return nil, false
		}
	}
	mst := map[string]int{}
	// MNA-SF: skor per pertanyaan diambil dari suffix "<huruf>_<skor>" nilai
	// select (spec §5 hook, template migration 000098).
	mnasf := map[string]int{}
	for _, d := range defs.Sections {
		// Kind readonly bukan input user (revisi plan 2026-11-18-anak-a1-1-be
		// titik 4): nilai selalu dari server/template → validasi jawaban/opsi
		// DILEWATI, apa pun yang dikirim klien untuk key itu tidak divalidasi.
		if d.Kind == "readonly" {
			continue
		}
		rawVal, present := payload.Sections[d.Key]
		if !present || clinicalSectionEmpty(rawVal) {
			warnings = append(warnings, "section '"+d.Key+"' kosong")
			continue
		}
		switch d.Kind {
		case "textarea", "text", "select":
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil || s == "" {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			// MST question answers carry their score in the select value.
			if n, err := strconv.Atoi(s); err == nil {
				mst[d.Key] = n
			}
			// MNA-SF question answers carry their score as the select value
			// suffix "<huruf>_<skor>" (mnasf_a.."f_3", spec §5 hook).
			if i := strings.IndexByte(s, '_'); i > 0 {
				if n, err := strconv.Atoi(s[i+1:]); err == nil {
					mnasf[s[:i]] = n
				}
			}
		case "multiselect":
			var vs []string
			if err := json.Unmarshal(rawVal, &vs); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			allowed := make(map[string]bool, len(d.Options))
			for _, o := range d.Options {
				allowed[o.Value] = true
			}
			for _, v := range vs {
				if v == "" {
					clinicalInvalidSection(c, d.Key)
					return nil, false
				}
				// options [] (mis. diagnosis_terkait, kode episode dinamis)
				// → string bebas (kosong di template tidak membatasi).
				if len(allowed) > 0 && !allowed[v] {
					clinicalInvalidSection(c, d.Key)
					return nil, false
				}
			}
		case "split":
			// Nilai tunggal ∈ options[].value (spec §5.1b); soft_required
			// berlaku seperti textarea (empty = warning, blok atas).
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			matched := false
			for _, o := range d.Options {
				if o.Value == s {
					matched = true
					break
				}
			}
			if !matched {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
		case "datetime":
			// RFC3339 (Zona merchant dikirim FE sebagai offset — spec §4.5).
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			if _, err := time.Parse(time.RFC3339, s); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
		case "statement":
			// Blok teks tetap dari template (spec §6.4) — tidak divalidasi;
			// nilai apa pun yang dikirim klien diabaikan.
		case "signature":
			// {strokes:[…], name, at} (spec §5.5): nama+waktu wajib (Ps 296(4));
			// strokes array boleh kosong saat draft (validator hanya dijalankan
			// pada draft — lengkap dipaksa guard saksi di SignClinicalFormHandler).
			var sig struct {
				Strokes []json.RawMessage `json:"strokes"`
				Name    string            `json:"name"`
				At      string            `json:"at"`
			}
			if err := json.Unmarshal(rawVal, &sig); err != nil || sig.Strokes == nil ||
				strings.TrimSpace(sig.Name) == "" {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			if _, err := time.Parse(time.RFC3339, sig.At); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
		case "number":
			var n json.Number
			if err := json.Unmarshal(rawVal, &n); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			if d.Key == "skor_mst" || d.Key == "skor_mnasf" {
				if v, err := n.Float64(); err == nil {
					mst[d.Key] = int(v)
				}
			}
		case "date":
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			if _, err := time.Parse("2006-01-02", s); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
		case "vitals":
			// STRICT v3 whitelist only for the tanda_vital section key (spec
			// 2026-11-10-cppt-pemeriksaan-v3 §Bentuk nilai #10); other vitals
			// sections (e.g. objective) keep the legacy path unchanged.
			if d.Key == "tanda_vital" {
				if !clinicalValidateVitalsV3(c, d.Key, rawVal) {
					return nil, false
				}
				continue
			}
			var vitals map[string]float64
			if err := json.Unmarshal(rawVal, &vitals); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			for k, v := range vitals {
				if k == "pain_score" {
					// NRS 0–10 inclusive (0 = no pain; review A4).
					if v < 0 || v > 10 {
						clinicalInvalidSection(c, d.Key)
						return nil, false
					}
					continue
				}
				if v <= 0 || v >= 1000 {
					clinicalInvalidSection(c, d.Key)
					return nil, false
				}
			}
		case "repeatable":
			var rows []map[string]json.RawMessage
			if err := json.Unmarshal(rawVal, &rows); err != nil {
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
			fieldDefs := make(map[string]clinicalRepeatableFieldDef, len(d.Fields))
			for _, f := range d.Fields {
				fieldDefs[f.Key] = f
			}
			for _, row := range rows {
				for fk, fv := range row {
					fd, known := fieldDefs[fk]
					if !known {
						c.JSON(http.StatusBadRequest, gin.H{"error": "unknown field '" + fk + "' di section '" + d.Key + "'"})
						return nil, false
					}
					if err := clinicalRepeatableFieldOk(fv, fd); err != nil {
						if errors.Is(err, errClinicalFieldGeneric) {
							clinicalInvalidSection(c, d.Key)
						} else {
							c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
						}
						return nil, false
					}
				}
			}
		case "diagnosis":
			var dx struct {
				Narrative *string           `json:"narrative"`
				Diagnoses []json.RawMessage `json:"diagnoses"`
			}
			if err := json.Unmarshal(rawVal, &dx); err != nil || dx.Narrative == nil {
				// narrative wajib; diagnoses hilang = kosong (soft_required,
				// warning FE — review A3). Item shape/suspect divalidasi saat
				// sign (persistSignDiagnoses — remedial 6536088, semantik
				// fase 1: create/update menerima diagnoses bentuk apa pun).
				clinicalInvalidSection(c, d.Key)
				return nil, false
			}
		case "radio_conditional", "antropometri", "physical_exam", "consciousness", "rtl", "rekomendasi":
			// SOAP v3 kinds (clinical_form_kinds.go) — dispatch per kind.
			// Other kinds (calc) keep their legacy fall-through below.
			if !clinicalValidateKindV3(c, d, rawVal) {
				return nil, false
			}
		}
	}
	// MST consistency (spec §5.1/§5.2): skor_mst must equal the sum of the
	// three question scores and risiko_gizi must follow skor >= 2.
	if formType == "ases_gizi_skrining" {
		if skor, ok := mst["skor_mst"]; ok {
			var risiko string
			if r, okR := payload.Sections["risiko_gizi"]; okR && !clinicalSectionEmpty(r) {
				_ = json.Unmarshal(r, &risiko)
			}
			sum := mst["mst_penurunan_bb"] + mst["mst_nafsu_makan"] + mst["mst_sakit_akut"]
			want := "tidak_berisiko"
			if skor >= 2 {
				want = "berisiko"
			}
			if len(mst) < 4 || sum != skor || risiko != want {
				c.JSON(http.StatusBadRequest, gin.H{"error": "skor MST tidak konsisten"})
				return nil, false
			}
		}
	}
	// MNA-SF consistency (spec §5 hook, pola MST): skor_mnasf must equal the
	// sum of the six "<huruf>_<skor>" answers (total 0..14) and
	// interpretasi_mnasf must follow the band of the total. Partial drafts
	// without skor_mnasf pass (same policy as MST).
	if formType == "ases_gizi_mnasf" {
		if skor, ok := mst["skor_mnasf"]; ok {
			var interp string
			if r, okR := payload.Sections["interpretasi_mnasf"]; okR && !clinicalSectionEmpty(r) {
				_ = json.Unmarshal(r, &interp)
			}
			sum := mnasf["a"] + mnasf["b"] + mnasf["c"] + mnasf["d"] + mnasf["e"] + mnasf["f"]
			want := "malnutrisi"
			if skor >= 12 {
				want = "normal"
			} else if skor >= 8 {
				want = "berisiko"
			}
			if len(mnasf) < 6 || sum != skor || sum < 0 || sum > 14 || interp != want {
				c.JSON(http.StatusBadRequest, gin.H{"error": "skor MNA-SF tidak konsisten"})
				return nil, false
			}
		}
	}
	// Calc consistency (spec 2a §6.3, pattern MST recompute): a calc value may
	// only be filled when its inputs allow the recomputation. All inputs empty
	// → calc must be empty/absent (filled = soft warning, not an error);
	// partial inputs → calc filled = 400, calc empty = pass (FE inline warning).
	for _, d := range defs.Sections {
		if d.Kind != "calc" {
			continue
		}
		rawVal, present := payload.Sections[d.Key]
		calcFilled := present && !clinicalSectionEmpty(rawVal)
		complete, anyFilled, texts, nums := clinicalCalcInputs(payload.Sections, d.Calc.Inputs)
		if !complete {
			if !calcFilled {
				continue
			}
			// GCS "t": any filled input "t" pins the total to "T" even before
			// the remaining inputs are known (spec 2a Task 2 test c).
			if d.Calc.Formula == "gcs" && clinicalCalcIsT(rawVal, texts) {
				continue
			}
			if anyFilled {
				c.JSON(http.StatusBadRequest, gin.H{"error": "kalkulasi " + d.Key + " tidak konsisten"})
				return nil, false
			}
			warnings = append(warnings, "kalkulasi '"+d.Key+"' terisi tanpa input lengkap")
			continue
		}
		if !calcFilled {
			continue
		}
		inconsistent := false
		switch d.Calc.Formula {
		case "gcs":
			t := false
			sum := 0
			for _, s := range texts {
				if s == "t" {
					t = true
					continue
				}
				n, err := strconv.Atoi(s)
				if err != nil {
					inconsistent = true
					break
				}
				sum += n
			}
			if t {
				inconsistent = !clinicalCalcIsT(rawVal, texts)
			} else {
				v, ok := clinicalCalcNumber(rawVal)
				inconsistent = !ok || int(v) != sum
			}
		case "imt":
			expected := math.Round(nums["objective.weight_kg"]/math.Pow(nums["objective.height_cm"]/100, 2)*10) / 10
			v, ok := clinicalCalcNumber(rawVal)
			inconsistent = !ok || math.Abs(v-expected) > 0.1+1e-9
		default:
			// Unknown formula = malformed template shape.
			c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported section kind: calc"})
			return nil, false
		}
		if inconsistent {
			c.JSON(http.StatusBadRequest, gin.H{"error": "kalkulasi " + d.Key + " tidak konsisten"})
			return nil, false
		}
	}
	// SOAP v3 calc consistency (spec 2026-11-10-cppt-pemeriksaan-v3 §Validasi
	// server): imt/imt_kategori, gcs/kategori/pupil_score/gcs_p,
	// news2_total — recompute vs user value after shape validation.
	if !clinicalValidateCalcV3(c, payload.Sections, birthDate) {
		return nil, false
	}
	return warnings, true
}

// validateTindakanConcepts checks every sections.tindakan row with a
// non-empty concept_id against the ICD-9-CM code system (spec
// 2026-11-10-cppt-pemeriksaan-v3 §Bentuk nilai #18; query EXISTS persis
// tariff.go:82-86). Called from Create/Update handlers AFTER
// validateClinicalFormData succeeded — the validator has no tx, the handler
// runs ambient RunRequestTx so a 400 auto-rolls back. Rows without
// concept_id (partial draft) are accepted. The returned error message is the
// contract 400 message; DB errors are written as 500 inside (responded → the
// caller must not overwrite, see c.Writer.Written()).
func validateTindakanConcepts(c *gin.Context, raw json.RawMessage) error {
	var payload struct {
		Sections map[string]json.RawMessage `json:"sections"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &payload) != nil {
		return nil
	}
	rawT, ok := payload.Sections["tindakan"]
	if !ok || clinicalSectionEmpty(rawT) {
		return nil
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(rawT, &rows); err != nil {
		return errors.New("invalid value for section 'tindakan'")
	}
	for _, row := range rows {
		rawCID, present := row["concept_id"]
		if !present || string(rawCID) == "null" {
			continue
		}
		var conceptIDStr string
		if err := json.Unmarshal(rawCID, &conceptIDStr); err != nil {
			return errors.New("invalid value for section 'tindakan'")
		}
		if conceptIDStr == "" {
			continue
		}
		id, okID := parseUUID(conceptIDStr)
		if !okID {
			return errors.New("invalid value for section 'tindakan'")
		}
		var exists bool
		err := TxFromContext(c).QueryRow(c.Request.Context(), `
			SELECT EXISTS(SELECT 1 FROM terminology.concept ct
			JOIN terminology.code_system cs ON cs.id = ct.code_system_id
			WHERE ct.id = $1 AND ct.is_active AND ct.is_selectable AND cs.system_uri = $2)`,
			id, icd9cmSystemURI).Scan(&exists)
		if err != nil {
			respondInternalError(c, err)
			return err
		}
		if !exists {
			return errors.New("tindakan harus konsep ICD-9-CM aktif")
		}
	}
	return nil
}

// clinicalCalcInputs reads the current values of a calc definition's inputs
// (spec 2a §6.3): bare section keys resolve to select strings ("gcs" E/V/M),
// "<section>.<field>" paths resolve to numbers of that section object
// ("imt" ← objective.weight_kg / objective.height_cm). complete = every input
// filled; anyFilled = at least one filled (partial inputs).
func clinicalCalcInputs(sections map[string]json.RawMessage, inputs []string) (complete, anyFilled bool, texts []string, nums map[string]float64) {
	complete, anyFilled = true, false
	texts = []string{}
	nums = map[string]float64{}
	for _, in := range inputs {
		sec, field, isPath := strings.Cut(in, ".")
		filled := false
		if isPath {
			var m map[string]json.Number
			if r, ok := sections[sec]; ok && !clinicalSectionEmpty(r) {
				_ = json.Unmarshal(r, &m)
			}
			if n, ok := m[field]; ok {
				if v, err := n.Float64(); err == nil {
					nums[in] = v
					filled = true
				}
			}
		} else {
			var s string
			if r, ok := sections[in]; ok && !clinicalSectionEmpty(r) {
				if err := json.Unmarshal(r, &s); err == nil && s != "" {
					texts = append(texts, s)
					filled = true
				}
			}
		}
		if filled {
			anyFilled = true
		} else {
			complete = false
		}
	}
	return complete, anyFilled, texts, nums
}

// clinicalCalcIsT reports a gcs calc value consistent with a "t" input: at
// least one filled input is "t" and the calc value is exactly the string "T".
func clinicalCalcIsT(raw json.RawMessage, texts []string) bool {
	hasT := false
	for _, s := range texts {
		if s == "t" {
			hasT = true
		}
	}
	if !hasT {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	return s == "T"
}

// clinicalCalcNumber reads a calc section value as a number (JSON number or
// numeric string); the "T" string form is handled by the gcs branch.
func clinicalCalcNumber(raw json.RawMessage) (float64, bool) {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		if v, err := n.Float64(); err == nil {
			return v, true
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

// errClinicalFieldGeneric marks the pre-existing generic failure path: the
// caller answers with the usual "invalid value for section" message.
var errClinicalFieldGeneric = errors.New("invalid repeatable field value")

// clinicalRepeatableFieldOk validates one repeatable row value against its
// field def (spec 2a §6.2: text/select/date; v3 §Bentuk nilai #18: number =
// json.Number, time = HH:MM, boolean = bool; v5 2026-11-20 §3.2: text_multi =
// string|array of string union, canvas_marks = figure-id → strokes).
// Returns nil when valid; errClinicalFieldGeneric keeps the legacy generic
// section message, other errors carry their literal client-facing message.
func clinicalRepeatableFieldOk(raw json.RawMessage, fd clinicalRepeatableFieldDef) error {
	switch fd.Type {
	case "number":
		// json.Number would also accept a JSON string (it has string kind) —
		// reject quoted values so `tarif_snapshot:"150000"` fails.
		if len(raw) > 0 && raw[0] == '"' {
			return errClinicalFieldGeneric
		}
		var n json.Number
		if json.Unmarshal(raw, &n) != nil {
			return errClinicalFieldGeneric
		}
		return nil
	case "boolean":
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return errClinicalFieldGeneric
		}
		return nil
	case "time":
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return errClinicalFieldGeneric
		}
		if !clinicalTimeRe.MatchString(s) {
			return errClinicalFieldGeneric
		}
		return nil
	case "text_multi":
		// Union (spec 2026-11-20 §2 aturan 2): legacy string stays valid;
		// array items must be non-empty ≤128 runes, ≤28 items.
		var arr []string
		if json.Unmarshal(raw, &arr) == nil {
			if len(arr) > 28 {
				return errors.New("invalid text_multi value")
			}
			for _, it := range arr {
				it = strings.TrimSpace(it)
				if it == "" || len([]rune(it)) > 128 {
					return errors.New("invalid text_multi value")
				}
			}
			return nil
		}
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return errors.New("invalid text_multi value")
		}
		s = strings.TrimSpace(s)
		if s == "" || len([]rune(s)) > 128 {
			return errors.New("invalid text_multi value")
		}
		return nil
	case "canvas_marks":
		// Spec 2026-11-20 §3.2 + v6 revisi 2026-11-21 (plan Task 3): top-level
		// figure-id → value; keys must be in the def whitelist when the def
		// declares `figures`. Per-figure value union: legacy stroke array
		// (clinicalStrokeOk, ≤50 strokes) or v6 object {strokes?, pins?,
		// legend?}. Pin/legend rules follow the organ-marks pattern
		// (clinicalMarksOk/clinicalLegendOk, clinical_form_kinds.go) with
		// aggregates across object-shaped figures PER ROW: ≤9 pins total,
		// n unique; legend key "1".."9" must reference a pin n of that figure.
		var figs map[string]json.RawMessage
		if json.Unmarshal(raw, &figs) != nil {
			return errors.New("invalid canvas_marks value")
		}
		allowed := make(map[string]bool, len(fd.Figures))
		for _, f := range fd.Figures {
			allowed[f] = true
		}
		// Deterministic visit order (pattern clinicalMarksOk): figureId sort
		// so aggregate guard order (too many pins before duplicate) does not
		// depend on Go's randomized map iteration.
		figIDs := make([]string, 0, len(figs))
		for id := range figs {
			figIDs = append(figIDs, id)
		}
		sort.Strings(figIDs)
		pinTotal := 0
		pinNums := map[int]bool{}
		for _, k := range figIDs {
			v := figs[k]
			if len(allowed) > 0 && !allowed[k] {
				return errors.New("unknown figure id " + k)
			}
			// Legacy shape: JSON array of strokes.
			var strokes []json.RawMessage
			if json.Unmarshal(v, &strokes) == nil {
				if len(strokes) > 50 {
					return errors.New("too many strokes")
				}
				for _, st := range strokes {
					if !clinicalStrokeOk(st) {
						return errors.New("invalid canvas_marks value")
					}
				}
				continue
			}
			// v6 shape: JSON object {strokes?, pins?, legend?}.
			var fig map[string]json.RawMessage
			if json.Unmarshal(v, &fig) != nil {
				return errors.New("invalid canvas_marks value")
			}
			for fk := range fig {
				if fk != "strokes" && fk != "pins" && fk != "legend" {
					return errors.New("invalid canvas_marks value")
				}
			}
			figPinNums := map[int]bool{}
			if rawStrokes, present := fig["strokes"]; present && string(rawStrokes) != "null" {
				var st []json.RawMessage
				if json.Unmarshal(rawStrokes, &st) != nil {
					return errors.New("invalid canvas_marks value")
				}
				if len(st) > 50 {
					return errors.New("too many strokes")
				}
				for _, s := range st {
					if !clinicalStrokeOk(s) {
						return errors.New("invalid canvas_marks value")
					}
				}
			}
			if rawPins, present := fig["pins"]; present && string(rawPins) != "null" {
				// json.Number rejects quoted / non-number x,y (NaN is not
				// valid JSON at all; float64 parse failure rejects the rest).
				var pins []struct {
					X json.Number `json:"x"`
					Y json.Number `json:"y"`
					N *int        `json:"n"`
				}
				if json.Unmarshal(rawPins, &pins) != nil {
					return errors.New("invalid canvas_marks value")
				}
				for _, p := range pins {
					x, errX := p.X.Float64()
					y, errY := p.Y.Float64()
					if errX != nil || errY != nil || math.IsNaN(x) || math.IsNaN(y) ||
						x < 0 || x > 1 || y < 0 || y > 1 ||
						p.N == nil || *p.N < 1 || *p.N > 9 {
						return errors.New("invalid canvas_marks value")
					}
					pinTotal++
					if pinTotal > 9 {
						return errors.New("too many pins")
					}
					if pinNums[*p.N] {
						return errors.New("duplicate pin number")
					}
					pinNums[*p.N] = true
					figPinNums[*p.N] = true
				}
			}
			if rawLegend, present := fig["legend"]; present && string(rawLegend) != "null" {
				var legend map[string]json.RawMessage
				if json.Unmarshal(rawLegend, &legend) != nil {
					return errors.New("invalid legend key")
				}
				for lk, rawVal := range legend {
					n, err := strconv.Atoi(lk)
					if err != nil || n < 1 || n > 9 || !figPinNums[n] {
						return errors.New("invalid legend key")
					}
					var s string
					if json.Unmarshal(rawVal, &s) != nil || len([]rune(s)) > 200 {
						return errors.New("invalid legend key")
					}
				}
			}
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return errClinicalFieldGeneric
	}
	switch fd.Type {
	case "text":
		return nil
	case "select":
		for _, o := range fd.Options {
			if o.Value == s {
				return nil
			}
		}
		return errClinicalFieldGeneric
	case "date":
		_, err := time.Parse("2006-01-02", s)
		if err != nil {
			return errClinicalFieldGeneric
		}
		return nil
	}
	return errClinicalFieldGeneric
}

// clinicalFormJSON maps a sqlcgen row to the snake_case contract shape (spec
// §9; the sqlcgen struct has no json tags — pattern admissionJSON).
func clinicalFormJSON(e sqlcgen.ClinicalFormFormInstance) gin.H {
	return gin.H{
		"id":                uuidJSON(e.ID),
		"company_id":        uuidJSON(e.CompanyID),
		"merchant_id":       uuidJSON(e.MerchantID),
		"admission_id":      uuidJSON(e.AdmissionID),
		"form_type":         e.FormType,
		"template_id":       uuidJSON(e.TemplateID),
		"template_version":  e.TemplateVersion,
		"form_data":         json.RawMessage(e.FormData),
		"status":            e.Status,
		"filled_by":         uuidJSON(e.FilledBy),
		"filled_at":         tsJSON(e.FilledAt),
		"signed_by":         uuidJSON(e.SignedBy),
		"signed_at":         tsJSON(e.SignedAt),
		"signature_hash":    textJSON(e.SignatureHash),
		"counter_signed_by": uuidJSON(e.CounterSignedBy),
		"counter_signed_at": tsJSON(e.CounterSignedAt),
		"addendum_to_id":    uuidJSON(e.AddendumToID),
		"addendum_reason":   textJSON(e.AddendumReason),
		"created_at":        tsJSON(e.CreatedAt),
		"updated_at":        tsJSON(e.UpdatedAt),
		"deleted_at":        tsJSON(e.DeletedAt),
		"deleted_by":        uuidJSON(e.DeletedBy),
		"row_version":       e.RowVersion,
	}
}

// ── Row → model adapters (fallout of migration 000116) ───────────────────
// The clinical_form queries select an explicit column list, so their sqlc Row
// structs lag the table model (missing the new procedure_taken_id) and are no
// longer assignable to ClinicalFormFormInstance. These adapters convert with
// ProcedureTakenID unset (NULL); response behavior is unchanged (plan
// 2026-12-03-cppt-tindakan-consent-api Task 2).

func formInstanceFromListByAdmission(r sqlcgen.ListClinicalFormInstancesByAdmissionRow) sqlcgen.ClinicalFormFormInstance {
	return sqlcgen.ClinicalFormFormInstance{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		AdmissionID: r.AdmissionID, FormType: r.FormType, TemplateID: r.TemplateID,
		TemplateVersion: r.TemplateVersion, FormData: r.FormData, Status: r.Status,
		FilledBy: r.FilledBy, FilledAt: r.FilledAt, SignedBy: r.SignedBy,
		SignedAt: r.SignedAt, SignatureHash: r.SignatureHash,
		CounterSignedBy: r.CounterSignedBy, CounterSignedAt: r.CounterSignedAt,
		AddendumToID: r.AddendumToID, AddendumReason: r.AddendumReason,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DeletedAt: r.DeletedAt,
		DeletedBy: r.DeletedBy, RowVersion: r.RowVersion,
	}
}

// Dengan procedure_taken_id ikut diseleksi (Task 4), kolom eksplisit Get/
// GetForUpdate kini sama dengan seluruh kolom tabel — sqlc memakai model
// ClinicalFormFormInstance langsung, jadi kedua adapter GET menjadi identitas
// (dipertahankan agar call-site tidak berubah).

func formInstanceFromGet(r sqlcgen.ClinicalFormFormInstance) sqlcgen.ClinicalFormFormInstance {
	return r
}

func formInstanceFromGetForUpdate(r sqlcgen.ClinicalFormFormInstance) sqlcgen.ClinicalFormFormInstance {
	return r
}

func formInstanceFromListByIDs(r sqlcgen.ListClinicalFormInstancesByAdmissionIDsRow) sqlcgen.ClinicalFormFormInstance {
	return sqlcgen.ClinicalFormFormInstance{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		AdmissionID: r.AdmissionID, FormType: r.FormType, TemplateID: r.TemplateID,
		TemplateVersion: r.TemplateVersion, FormData: r.FormData, Status: r.Status,
		FilledBy: r.FilledBy, FilledAt: r.FilledAt, SignedBy: r.SignedBy,
		SignedAt: r.SignedAt, SignatureHash: r.SignatureHash,
		CounterSignedBy: r.CounterSignedBy, CounterSignedAt: r.CounterSignedAt,
		AddendumToID: r.AddendumToID, AddendumReason: r.AddendumReason,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DeletedAt: r.DeletedAt,
		DeletedBy: r.DeletedBy, RowVersion: r.RowVersion,
	}
}

func formInstanceFromListByPerson(r sqlcgen.ListClinicalFormInstancesByPersonRow) sqlcgen.ClinicalFormFormInstance {
	return sqlcgen.ClinicalFormFormInstance{
		ID: r.ID, CompanyID: r.CompanyID, MerchantID: r.MerchantID,
		AdmissionID: r.AdmissionID, FormType: r.FormType, TemplateID: r.TemplateID,
		TemplateVersion: r.TemplateVersion, FormData: r.FormData, Status: r.Status,
		FilledBy: r.FilledBy, FilledAt: r.FilledAt, SignedBy: r.SignedBy,
		SignedAt: r.SignedAt, SignatureHash: r.SignatureHash,
		CounterSignedBy: r.CounterSignedBy, CounterSignedAt: r.CounterSignedAt,
		AddendumToID: r.AddendumToID, AddendumReason: r.AddendumReason,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt, DeletedAt: r.DeletedAt,
		DeletedBy: r.DeletedBy, RowVersion: r.RowVersion,
	}
}

// ListClinicalFormTemplatesHandler godoc
// @Summary List active clinical form templates (best scope per form_type)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Success 200 {object} apiResponse
// @Router /clinical/form-templates [get]
func ListClinicalFormTemplatesHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequireAnyPermissionForMerchant(c, merchantID, PermClinicalRecordView, PermClinicalNutritionWrite) {
		return
	}
	rows, err := sqlcgen.New(TxFromContext(c)).ListClinicalFormTemplates(c.Request.Context(),
		sqlcgen.ListClinicalFormTemplatesParams{CompanyID: AuthCompanyID(c), MerchantID: merchantID})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	scopeRank := map[string]int{"platform": 1, "company": 2, "merchant": 3}
	best := map[string]sqlcgen.ListClinicalFormTemplatesRow{}
	for _, r := range rows {
		if cur, seen := best[r.FormType]; !seen || scopeRank[r.Scope] > scopeRank[cur.Scope] {
			best[r.FormType] = r
		}
	}
	data := make([]gin.H, 0, len(best))
	for _, r := range best {
		data = append(data, gin.H{
			"id": uuidJSON(r.ID), "code": r.Code, "form_type": r.FormType,
			"category": r.Category, "name": r.Name, "scope": r.Scope,
			"version": r.Version,
			// sections as a JSON object, not a string.
			"sections": json.RawMessage(r.Sections),
		})
	}
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type createClinicalFormRequest struct {
	AdmissionID string          `json:"admission_id" binding:"required"`
	FormType    string          `json:"form_type" binding:"required"`
	FormData    json.RawMessage `json:"form_data"`
	// Pengait consent ↔ prosedur (Task 4, spec §5.3 #11): opsional; saat
	// terisi divalidasi (prosedur ada, satu merchant, satu admission).
	ProcedureTakenID *string `json:"procedure_taken_id"`
}

// CreateClinicalFormHandler godoc
// @Summary Create a draft clinical form entry (CPPT fase 1 = rawat jalan only)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param request body createClinicalFormRequest true "Form entry data"
// @Success 201 {object} apiResponse
// @Failure 400 {object} apiErrorResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/forms [post]
func CreateClinicalFormHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	var req createClinicalFormRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	tpl, found, err := resolveClinicalFormTemplate(ctx, q, AuthCompanyID(c), merchantID, req.FormType)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "template form tidak ditemukan"})
		return
	}
	if !RequirePermissionForMerchant(c, clinicalWritePerm(req.FormType, tpl.Category), merchantID) {
		return
	}
	admissionID, okID := parseUUID(req.AdmissionID)
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid admission_id"})
		return
	}
	admission, err := q.GetAdmissionByID(ctx, admissionID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && admission.MerchantID != merchantID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "admission tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if admission.Status == "cancelled" || admission.AdmissionType != "outpatient" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cppt fase 1 hanya rawat jalan"})
		return
	}
	var defs clinicalSectionsDef
	if err := json.Unmarshal(tpl.Sections, &defs); err != nil {
		respondInternalError(c, err)
		return
	}
	birth, okBirth := clinicalAdmissionBirthDate(c, q, admissionID)
	if !okBirth {
		return
	}
	warnings, okV := validateClinicalFormData(c, req.FormType, defs, req.FormData, birth)
	if !okV {
		return
	}
	// Validator rentang/konsistensi pemicu bumil (plan 2026-11-16-gizi-
	// maternal-1-be-hook Task 3, spec §5).
	if !clinicalValidateGiziPemicuBumil(c, req.FormType, admissionID, req.FormData) {
		return
	}
	formData := req.FormData
	if len(formData) == 0 {
		formData = json.RawMessage(`{"sections":{}}`)
	}
	// Validasi pengait prosedur (Task 4): prosedur ada, satu merchant,
	// belum soft-delete, dan admission-nya = admission form (mencegah
	// consent lintas admission menutup gate, spec §5.1).
	var procID pgtype.UUID
	if req.ProcedureTakenID != nil && strings.TrimSpace(*req.ProcedureTakenID) != "" {
		pid, okProc := parseUUID(*req.ProcedureTakenID)
		if !okProc {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_procedure"})
			return
		}
		proc, err := q.GetProcedureTaken(ctx, pid)
		if errors.Is(err, pgx.ErrNoRows) ||
			(err == nil && (proc.MerchantID != merchantID || proc.DeletedAt.Valid ||
				proc.AdmissionID != admissionID)) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_procedure"})
			return
		}
		if err != nil {
			respondInternalError(c, err)
			return
		}
		procID = pid
	}
	if err := validateTindakanConcepts(c, formData); err != nil && !c.Writer.Written() {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	} else if err != nil {
		return
	}
	entry, err := q.CreateClinicalFormInstance(ctx, sqlcgen.CreateClinicalFormInstanceParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID, AdmissionID: admissionID,
		FormType: req.FormType, TemplateID: tpl.TemplateID, TemplateVersion: tpl.Version,
		FormData: formData, FilledBy: AuthUserID(c), ProcedureTakenID: procID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Hook hasil skrining MST (FR-GZ-02, spec §5): write form sukses +
	// ases_gizi_skrining dengan skor_mst terisi → upsert
	// clinical.nutrition_screening_result (tx ambient; gagal = 500 rollback).
	if !persistGiziScreeningResult(c, entry.ID, admissionID, admission.PersonID) {
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"entry": clinicalFormJSON(entry), "warnings": warnings}, "meta": gin.H{}})
}

// ListClinicalFormsHandler godoc
// @Summary List clinical form entries of one admission (desc filled_at)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param admission_id query string true "Admission UUID"
// @Success 200 {object} apiResponse
// @Router /clinical/forms [get]
func ListClinicalFormsHandler(c *gin.Context) {
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalRecordView, merchantID) {
		return
	}
	admissionID, okID := parseUUID(c.Query("admission_id"))
	if !okID {
		c.JSON(http.StatusBadRequest, gin.H{"error": "admission_id query param is required"})
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	if _, err := q.GetAdmissionByID(ctx, admissionID); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "admission tidak ditemukan"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	seeGizi := clinicalUserHasPerm(c, q, merchantID, PermClinicalNutritionWrite)
	templates, err := q.ListClinicalFormTemplates(ctx, sqlcgen.ListClinicalFormTemplatesParams{
		CompanyID: AuthCompanyID(c), MerchantID: merchantID,
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	category := map[string]string{}
	for _, r := range templates {
		if _, seen := category[r.FormType]; !seen {
			category[r.FormType] = r.Category
		}
	}
	rows, err := q.ListClinicalFormInstancesByAdmission(ctx, sqlcgen.ListClinicalFormInstancesByAdmissionParams{
		AdmissionID: admissionID, Column2: false,
		// Filter opsional form_type_prefix (Task 4, spec §5.3 #11):
		// mis. 'consent_' untuk rail Consent.
		Column3: c.Query("form_type_prefix"),
	})
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Gizi forms need clinical.nutrition.write to be visible (spec §9:180);
	// RLS already scopes everything to the merchant.
	items := []gin.H{}
	for _, r := range rows {
		if !seeGizi && clinicalIsGiziForm(r.FormType, category[r.FormType]) {
			continue
		}
		items = append(items, clinicalFormJSON(formInstanceFromListByAdmission(r)))
	}
	c.JSON(http.StatusOK, gin.H{"data": items, "meta": gin.H{}})
}

// GetClinicalFormHandler godoc
// @Summary Get a clinical form entry by id (with addendum chain ids)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Form entry UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Router /clinical/forms/{id} [get]
func GetClinicalFormHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if !RequirePermission(c, PermClinicalRecordView) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	entry, err := q.GetClinicalFormInstance(c.Request.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	addendums, err := q.ListClinicalFormAddendums(c.Request.Context(), id)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	ids := make([]string, 0, len(addendums))
	for _, a := range addendums {
		ids = append(ids, a.ID.String())
	}
	data := clinicalFormJSON(formInstanceFromGet(entry))
	data["addendums"] = ids
	c.JSON(http.StatusOK, gin.H{"data": data, "meta": gin.H{}})
}

type updateClinicalFormRequest struct {
	FormData json.RawMessage `json:"form_data" binding:"required"`
}

// UpdateClinicalFormHandler godoc
// @Summary Update form_data of a draft entry (author only; signed = locked)
// @Tags clinical
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Form entry UUID"
// @Param request body updateClinicalFormRequest true "New form data"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/forms/{id} [patch]
func UpdateClinicalFormHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	// FOR UPDATE so a concurrent sign cannot slip between the checks and write.
	entry, err := q.GetClinicalFormInstanceForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	tpl, found, err := resolveClinicalFormTemplate(ctx, q, entry.CompanyID, merchantID, entry.FormType)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		c.JSON(http.StatusBadRequest, gin.H{"error": "template form tidak ditemukan"})
		return
	}
	if !RequirePermissionForMerchant(c, clinicalWritePerm(entry.FormType, tpl.Category), merchantID) {
		return
	}
	if entry.FilledBy != AuthUserID(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "hanya penulis entri"})
		return
	}
	if entry.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "entri sudah ditandatangani dan terkunci"})
		return
	}
	var req updateClinicalFormRequest
	if !bindJSONOrFields(c, &req) {
		return
	}
	var defs clinicalSectionsDef
	if err := json.Unmarshal(tpl.Sections, &defs); err != nil {
		respondInternalError(c, err)
		return
	}
	birth, okBirth := clinicalAdmissionBirthDate(c, q, entry.AdmissionID)
	if !okBirth {
		return
	}
	warnings, okV := validateClinicalFormData(c, entry.FormType, defs, req.FormData, birth)
	if !okV {
		return
	}
	// Validator rentang/konsistensi pemicu bumil (Task 3, spec §5).
	if !clinicalValidateGiziPemicuBumil(c, entry.FormType, entry.AdmissionID, req.FormData) {
		return
	}
	if err := validateTindakanConcepts(c, req.FormData); err != nil && !c.Writer.Written() {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	} else if err != nil {
		return
	}
	updated, err := q.UpdateClinicalFormInstanceDraft(ctx, sqlcgen.UpdateClinicalFormInstanceDraftParams{
		ID: id, FormData: req.FormData,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "entri sudah ditandatangani dan terkunci"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// Hook hasil skrining MST (FR-GZ-02, spec §5): idempoten per (form,
	// instrument) — PATCH berulang tetap 1 baris, nilai ter-UPDATE.
	if admission, err := q.GetAdmissionByID(ctx, updated.AdmissionID); err != nil {
		respondInternalError(c, err)
		return
	} else if !persistGiziScreeningResult(c, updated.ID, updated.AdmissionID, admission.PersonID) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"entry": clinicalFormJSON(updated), "warnings": warnings}, "meta": gin.H{}})
}

// DeleteClinicalFormHandler godoc
// @Summary Soft-delete a draft clinical form entry (author only)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Form entry UUID"
// @Success 200 {object} apiResponse
// @Failure 403 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/forms/{id} [delete]
func DeleteClinicalFormHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	entry, err := q.GetClinicalFormInstanceForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	tpl, found, err := resolveClinicalFormTemplate(ctx, q, entry.CompanyID, merchantID, entry.FormType)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		c.JSON(http.StatusBadRequest, gin.H{"error": "template form tidak ditemukan"})
		return
	}
	if !RequirePermissionForMerchant(c, clinicalWritePerm(entry.FormType, tpl.Category), merchantID) {
		return
	}
	if entry.FilledBy != AuthUserID(c) {
		c.JSON(http.StatusForbidden, gin.H{"error": "hanya penulis entri"})
		return
	}
	if entry.Status != "draft" {
		c.JSON(http.StatusConflict, gin.H{"error": "entri sudah ditandatangani dan terkunci"})
		return
	}
	if _, err := q.SoftDeleteClinicalFormInstance(ctx, sqlcgen.SoftDeleteClinicalFormInstanceParams{
		ID: id, DeletedBy: AuthUserID(c),
	}); errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusConflict, gin.H{"error": "entri sudah ditandatangani dan terkunci"})
		return
	} else if err != nil {
		respondInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"id": id.String(), "deleted": true}, "meta": gin.H{}})
}

// ── Print-payload consent (Task 4, spec §6 literal) ───────────────────────

// consentSigValue parses a flat form_data signature value ({strokes, name, at}).
func consentSigValue(raw json.RawMessage) (strokes json.RawMessage, name, at string) {
	var sig struct {
		Strokes json.RawMessage `json:"strokes"`
		Name    string          `json:"name"`
		At      string          `json:"at"`
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &sig)
	}
	return sig.Strokes, sig.Name, sig.At
}

// consentTextValue reads a flat top-level string value ("", never null).
func consentTextValue(raw json.RawMessage) string {
	var s string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// PrintClinicalFormPayloadHandler godoc
// @Summary Print payload of a signed consent form (spec §6)
// @Tags clinical
// @Produce json
// @Security BearerAuth
// @Param X-Merchant-ID header string true "Active merchant UUID"
// @Param id path string true "Form entry UUID"
// @Success 200 {object} apiResponse
// @Failure 404 {object} apiErrorResponse
// @Failure 409 {object} apiErrorResponse
// @Router /clinical/forms/{id}/print-payload [get]
func PrintClinicalFormPayloadHandler(c *gin.Context) {
	id, ok := parseUUID(c.Param("id"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	merchantID, ok := requireMerchantHeader(c)
	if !ok {
		return
	}
	if !RequirePermissionForMerchant(c, PermClinicalRecordView, merchantID) {
		return
	}
	q := sqlcgen.New(TxFromContext(c))
	ctx := c.Request.Context()
	entry, err := q.GetClinicalFormInstance(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !strings.HasPrefix(entry.FormType, "consent_") {
		c.JSON(http.StatusNotFound, gin.H{"error": "payload cetak hanya untuk form consent"})
		return
	}
	if entry.Status != "signed" {
		c.JSON(http.StatusConflict, gin.H{"error": "not_signed"})
		return
	}
	tpl, found, err := resolveClinicalFormTemplate(ctx, q, entry.CompanyID, merchantID, entry.FormType)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "template form tidak ditemukan"})
		return
	}
	admission, err := q.GetAdmissionByID(ctx, entry.AdmissionID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	person, err := q.GetPersonByID(ctx, admission.PersonID)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "entri tidak ditemukan"})
		return
	}
	if err != nil {
		respondInternalError(c, err)
		return
	}
	merchantName, err := q.GetMerchantDisplayName(ctx, merchantID)
	if err != nil {
		respondInternalError(c, err)
		return
	}
	// 7 butir + checklist dibaca dari form_data — bentuk FLAT top-level untuk
	// consent (spec §5.5:124; pola konsisten consentWitnessGuardMessage).
	var fd map[string]json.RawMessage
	_ = json.Unmarshal(entry.FormData, &fd)
	butir := []string{"diagnosis", "indikasi", "tindakan_tujuan", "risiko_komplikasi",
		"alternatif_risiko", "risiko_tidak_dilakukan", "prognosis"}
	sections := gin.H{}
	for _, k := range butir {
		sections[k] = consentTextValue(fd[k])
	}
	var checklist []string
	if raw := fd["checklist_risiko"]; len(raw) > 0 {
		_ = json.Unmarshal(raw, &checklist)
	}
	if checklist == nil {
		checklist = []string{}
	}
	pasienStrokes, pasienName, pasienAt := consentSigValue(fd["ttd_pasien"])
	saksiStrokes, _, saksiAt := consentSigValue(fd["ttd_saksi"])
	// Nama dokter penanda tangan: person terkait user, fallback username.
	dokterName := ""
	if user, err := q.GetAppUserByID(ctx, entry.SignedBy); err != nil {
		respondInternalError(c, err)
		return
	} else if user.PersonID.Valid {
		if p, err := q.GetPersonByID(ctx, user.PersonID); err != nil {
			respondInternalError(c, err)
			return
		} else {
			dokterName = p.FullName
		}
	} else {
		dokterName = user.Username
	}
	hashShort := ""
	if h := entry.SignatureHash.String; len(h) >= 8 {
		hashShort = h[:8]
	}
	// Prosedur terkait (bila consent terkait tindakan): name = service_item,
	// code = concept (spec §6 procedure{name,code}).
	procName, procCode := "", ""
	if entry.ProcedureTakenID.Valid {
		info, err := q.GetProcedurePrintInfo(ctx, entry.ProcedureTakenID)
		if err == nil {
			procName, procCode = info.ProcedureName, consentTextOrEmpty(info.ProcedureCode)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			respondInternalError(c, err)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"kind":  "consent",
		"title": tpl.Name,
		"patient": gin.H{"name": person.FullName, "record_no": textJSON(person.MedicalRecordNo),
			"birth_date": dateJSON(person.BirthDate), "gender": textJSON(person.Gender)},
		"merchant_name": merchantName,
		"form": gin.H{"form_type": entry.FormType, "signed_at": tsJSON(entry.SignedAt),
			"signed_by_name": dokterName},
		"sections":  sections,
		"checklist": checklist,
		// Per-topik (plan 2026-12-04-cppt-tindakan-revisi-api Task 5, spec
		// §6.4): sections template urut + form_data mentah untuk cetak v2.
		// Key "sections" lama (map butir 7, FE cetak v1) TIDAK diubah.
		"template_sections": tplSectionsArray(tpl.Sections),
		"data":              json.RawMessage(entry.FormData),
		"signatures": gin.H{
			"pasien": gin.H{"name": pasienName, "at": pasienAt,
				"strokes": pasienStrokes},
			"saksi": gin.H{"name": consentTextValue(fd["saksi_nama"]), "role": consentTextValue(fd["saksi_user_id"]),
				"at": saksiAt, "strokes": saksiStrokes},
			"dokter": gin.H{"name": dokterName, "at": tsJSON(entry.SignedAt), "hash_short": hashShort},
		},
		"procedure": gin.H{"name": procName, "code": procCode},
	}, "meta": gin.H{}})
}

// tplSectionsArray unwraps the template sections column
// ({"sections":[…]}) into the ordered array of section defs; unparseable
// templates render as an empty array (print payload never 500s on shape).
func tplSectionsArray(raw []byte) []clinicalSectionDef {
	var defs clinicalSectionsDef
	_ = json.Unmarshal(raw, &defs)
	if defs.Sections == nil {
		return []clinicalSectionDef{}
	}
	return defs.Sections
}

// consentTextOrEmpty narrows a sqlc scalar (string | pgtype.Text) to string.
func consentTextOrEmpty(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case pgtype.Text:
		return t.String
	}
	return ""
}
