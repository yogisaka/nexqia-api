// internal/server/nutrition_determinant.go
// Flag determinan non-gizi per-person (plan 2026-11-27-gizi-stunting-g1-api
// Task 2, spec §6.6): infeksi (diagnosis ICD-10 A/B lintas admission),
// imunisasi A2 (reuse mesin status imunisasi_care.go), WASH
// (clinical.person_environment_context, migration 000111), sos-ek (penjamin
// admission terakhir). Dipakai trigger evaluateGiziRisk (nutrition_risk.go)
// dan agregasi endpoint determinan (plan Task 4).
package server

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yogisaka/nexqia-api/internal/db/sqlcgen"
)

// giziDeterminantResult flag determinan person (kontrak plan Task 2, urutan
// field literal). WashStatus ∈ buruk|cukup|baik|belum_diisi;
// WashBurukTersedia = data WASH cukup untuk memicu trigger (status buruk —
// tanpa baris context false → trigger tidak aktif). InfeksiAktif =
// primary_display diagnosis pemicu aktif ("" bila tidak ada).
type giziDeterminantResult struct {
	InfeksiAktif      string
	InfeksiRiwayat    bool
	ImunisasiTertunda bool
	WashStatus        string
	WashBurukTersedia bool
	SosEkRentan       bool
}

// giziDeterminantFlags evaluasi keempat domain determinan spec §6.6 untuk
// satu person pada hari transaksi `txDay` (txDayStart zona merchant).
//   - infeksi: baris A/B TERBARU menentukan status — aktif bila admission_at
//     >= txDay-30 hari; riwayat bila lebih tua tapi dalam 1 tahun (display-only).
//     clinical.diagnosis tanpa person_id → sumber admission = query JOIN
//     ListRecentDiagnosesByPerson (urut admission_at DESC).
//   - imunisasi: reuse computeImunStatus (imunisasi_care.go, endpoint FE
//     getImmunizationStatus) — tertunda = agregat 'telat'; gate profil
//     balita/anak dilakukan PEMANGGIL (trigger), bukan di sini.
//   - WASH: definisi literal spec §6.6 (semua boolean NOT NULL, tanpa
//     NULL-handling); tanpa baris context → belum_diisi.
//   - sos-ek: penjamin admission terakhir person — admission terakhir dibaca
//     dari baris diagnosis teratas (query per-person yang tersedia); admission
//     tanpa diagnosis tidak terlihat di sumber ini (konsisten domain infeksi).
//     Rentan bila primary_payer_id IS NULL (seed payer bernama 'Pasien Umum',
//     bukan 'Umum' — kriteria tambah lower(nama)='umum' tidak aktif).
func giziDeterminantFlags(ctx context.Context, tx *sqlcgen.Queries, person sqlcgen.CorePerson, txDay time.Time) (giziDeterminantResult, error) {
	var flags giziDeterminantResult

	// Infeksi + sumber admission terakhir (satu query untuk dua domain).
	dxRows, err := tx.ListRecentDiagnosesByPerson(ctx, person.ID)
	if err != nil {
		return flags, err
	}
	aktifSejak := txDay.AddDate(0, 0, -30)
	riwayatSejak := txDay.AddDate(-1, 0, 0)
	for _, r := range dxRows {
		code := r.PrimaryCode
		if code == "" || (code[0] != 'A' && code[0] != 'B') {
			continue
		}
		at := r.AdmissionAt.Time
		switch {
		case !at.Before(aktifSejak):
			flags.InfeksiAktif = r.PrimaryDisplay
		case !at.Before(riwayatSejak):
			flags.InfeksiRiwayat = true
		}
		break // baris A/B terbaru (urut admission_at DESC) menentukan status
	}
	if len(dxRows) > 0 {
		adm, err := tx.GetAdmissionByID(ctx, dxRows[0].AdmissionID)
		if err != nil {
			return flags, err
		}
		flags.SosEkRentan = !adm.PrimaryPayerID.Valid
	}

	// Imunisasi A2 — reuse mesin status endpoint /clinical/immunization/status.
	if person.BirthDate.Valid {
		jadwal, err := tx.ListProgramImmunizationSchedule(ctx)
		if err != nil {
			return flags, err
		}
		seen := map[string]bool{}
		var riwayat []sqlcgen.ClinicalPersonRiwayatVaksin
		for _, j := range jadwal {
			if seen[j.AntigenSlug] {
				continue
			}
			seen[j.AntigenSlug] = true
			rows, err := tx.ListPersonVaksin(ctx, sqlcgen.ListPersonVaksinParams{
				PersonID: person.ID, AntigenSlug: j.AntigenSlug,
			})
			if err != nil {
				return flags, err
			}
			riwayat = append(riwayat, rows...)
		}
		gender := ""
		if person.Gender.Valid {
			gender = person.Gender.String
		}
		res := computeImunStatus(jadwal, riwayat, person.BirthDate, gender, txDay)
		// Tertunda = agregat 'telat' DAN sudah ada catatan vaksinasi: tanpa
		// satu pun riwayat, status imunisasi belum diisi (paralel dengan
		// WASH belum_diisi — tanpa data bukan pemicu determinan).
		flags.ImunisasiTertunda = res.Agregat == "telat" && len(riwayat) > 0
	}

	// WASH — definisi literal spec §6.6.
	wctx, err := tx.GetPersonEnvironmentContextByPerson(ctx, sqlcgen.GetPersonEnvironmentContextByPersonParams{
		CompanyID: person.CompanyID, PersonID: person.ID,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		flags.WashStatus = "belum_diisi"
	case err != nil:
		return flags, err
	default:
		buruk := wctx.SumberAirMinum == "sungai_mata_air_tak_terlindungi" ||
			wctx.SumberAirMinum == "danau_kolam_tak_terlindungi" ||
			wctx.Jamban == "sembarangan" ||
			(!wctx.OlahAirRebus && !wctx.OlahAirWadahAman)
		cukup := !buruk && (!wctx.KlosetAntiVektor ||
			!wctx.CtpsTempat || !wctx.CtpsAirMengalir || !wctx.CtpsSabun ||
			!wctx.SampahTidakSerakan || !wctx.SampahTempatTertutup || !wctx.SampahPilah ||
			!wctx.SampahTidakBakar || !wctx.SampahTidakBuangSungai ||
			!wctx.LimbahTidakGenangan || !wctx.LimbahSaluranKedap || !wctx.LimbahSumurResapan)
		switch {
		case buruk:
			flags.WashStatus = "buruk"
			flags.WashBurukTersedia = true
		case cukup:
			flags.WashStatus = "cukup"
		default:
			flags.WashStatus = "baik"
		}
	}
	return flags, nil
}
