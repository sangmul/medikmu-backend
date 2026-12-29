package domain_test

import (
	"strings"
	"testing"

	"github.com/sangmul/medikmu-backend/internal/radiology/domain"
)

func TestExamCatalogue(t *testing.T) {
	if len(domain.Exams) != 5 {
		t.Fatalf("exams = %d", len(domain.Exams))
	}
	e, ok := domain.ExamByCode("chest_xray")
	if !ok || e.Modality != domain.Xray || e.Price != 180000 {
		t.Fatalf("chest_xray = %+v", e)
	}
	if _, ok := domain.ExamByCode("mri"); ok {
		t.Fatal("mri is not in the catalogue")
	}
}

func TestChartLine(t *testing.T) {
	if got := domain.ChartLine("Chest X-ray", "No consolidation.\n  Heart size normal.", false); got != "Chest X-ray reported: No consolidation. Heart size normal." {
		t.Fatalf("line = %q", got)
	}
	if got := domain.ChartLine("Chest X-ray", "Large effusion", true); !strings.HasSuffix(got, "(critical finding, phoned)") {
		t.Fatalf("critical line = %q", got)
	}
	long := domain.ChartLine("Chest X-ray", strings.Repeat("a", 500), false)
	if !strings.HasSuffix(long, "...") || len([]rune(long)) > 200 {
		t.Fatalf("long line = %d runes", len([]rune(long)))
	}
}
