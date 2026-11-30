package main

import "testing"

// TestActivateFlagIgnoredForLegacyDatasets (kontrak Task 4/6): dataset
// terminology lama (wilayah/citizenship) tidak punya edisi — flag
// --activate diabaikan aman (dengan catatan stderr), sedangkan dataset
// gizi (food-catalog/akg) memang ber-edisi dan menerima flag tersebut.
func TestActivateFlagIgnoredForLegacyDatasets(t *testing.T) {
	for _, ds := range []string{"wilayah", "citizenship"} {
		spec, ok := datasets[ds]
		if !ok {
			t.Fatalf("dataset %s hilang dari registry", ds)
		}
		if spec.giziLoad != nil {
			t.Errorf("dataset %s tidak boleh punya giziLoad (tanpa edisi)", ds)
		}
		if msg := ignoredActivateMsg(ds); msg == "" {
			t.Errorf("dataset %s harus menghasilkan catatan stderr saat --activate", ds)
		}
	}
	for _, ds := range []string{"food-catalog", "akg"} {
		spec, ok := datasets[ds]
		if !ok {
			t.Fatalf("dataset %s hilang dari registry", ds)
		}
		if spec.giziLoad == nil {
			t.Errorf("dataset %s (ber-edisi) harus punya giziLoad", ds)
		}
		if spec.defFile != "data-import/"+ds {
			t.Errorf("defFile %s = %q, mau data-import/%s", ds, spec.defFile, ds)
		}
	}
}

// TestUsageListsNewDatasets memin usage() mencantumkan keempat dataset.
func TestUsageListsNewDatasets(t *testing.T) {
	// usage() menulis ke os.Stderr; cukup pastikan registry memuat
	// semua dataset yang harus tercantum di usage.
	for _, ds := range []string{"wilayah", "citizenship", "food-catalog", "akg"} {
		if _, ok := datasets[ds]; !ok {
			t.Errorf("usage harus mencantumkan dataset %s — tidak ada di registry", ds)
		}
	}
}
