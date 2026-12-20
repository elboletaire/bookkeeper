package triage

import (
	"encoding/json"
	"testing"
)

func TestSizeBytes(t *testing.T) {
	tests := []struct {
		name string
		gb   float64
		want int64
	}{
		{"zero", 0, 0},
		{"negative", -3, 0},
		{"one GiB rounds up with margin", 1.0, 1079110534},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Row{DataSizeGB: tt.gb}
			if got := r.SizeBytes(); got != tt.want {
				t.Fatalf("SizeBytes() = %d, want %d", got, tt.want)
			}
		})
	}
}

const sampleRow = `{"btih": "e88eeb51f766be3ba91622f5a6a97a59e4a6bfa4", "name": "annas_archive_data__aacid__upload_files_magazines__20260404T231822Z--20260404T231823Z.torrent", "group": "managed_by_aa", "source": "aa_magazines", "data_size_gb": 279.41, "is_metadata": false, "old_seeders": 0, "old_leechers": 7, "live_seeders": 0, "live_leechers": 70, "live_completed": 0, "danger": "dead", "anna_score": -1, "magnet": "magnet:?xt=urn:btih:e88eeb51f766be3ba91622f5a6a97a59e4a6bfa4&dn=annas_archive_data__aacid__upload_files_magazines__20260404T231822Z--20260404T231823Z.torrent&tr=udp://tracker.opentrackr.org:1337/announce&tr=udp%3A%2F%2Fopen.tracker.cl%3A1337%2Fannounce&tr=udp%3A%2F%2Ftracker.torrent.eu.org%3A451%2Fannounce&tr=udp%3A%2F%2Fopen.stealth.si%3A80%2Fannounce", "aa_seeding": true, "obsolete": false, "prev_seeders": 0, "trend": "bleeding"}`

func TestDecodeSampleRow(t *testing.T) {
	var r Row
	if err := json.Unmarshal([]byte(sampleRow), &r); err != nil {
		t.Fatal(err)
	}
	if r.BTIH != "e88eeb51f766be3ba91622f5a6a97a59e4a6bfa4" || r.Source != "aa_magazines" {
		t.Fatalf("unexpected identity: %+v", r)
	}
	if r.DataSizeGB != 279.41 || r.Danger != DangerDead || r.AnnaScore != -1 {
		t.Fatalf("unexpected size/danger/score: %+v", r)
	}
	if !r.AASeeding || r.Obsolete || r.Trend != "bleeding" || r.LiveLeechers != 70 {
		t.Fatalf("unexpected flags: %+v", r)
	}
	if r.Magnet == "" {
		t.Fatal("magnet not decoded")
	}
}
