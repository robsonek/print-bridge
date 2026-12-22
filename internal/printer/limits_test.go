package printer

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// Budżet potwierdzenia rośnie z liczbą kopii tak samo jak z liczbą etykiet.
func TestConfirmBudgetCountsCopies(t *testing.T) {
	states := []int{JobProcessing, JobProcessing, JobProcessing, JobCompleted}
	p := newPrinter(&fakeBackend{reachable: true, states: states, hsOK: true})
	p.ConfirmTimeoutPolls = 2
	if res, e := p.Print(context.Background(), []byte("^XA^XZ"), 3, nil); e != nil || res.Status != "printed" {
		t.Errorf("3 kopie: res=%+v err=%v, want printed", res, e)
	}
}

func TestPDFLimits(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm not installed")
	}
	many := make([]pdfPage, 51)
	for i := range many {
		many[i] = pdfPage{w: 288, h: 432}
	}
	for name, c := range map[string]struct {
		pages []pdfPage
		want  string
	}{
		"za wysoka":     {[]pdfPage{{w: 288, h: 2900}}, "too long"},
		"za dużo stron": {many, "51 pages"},
	} {
		for _, width := range []int{104, 0} { // 0 = bez guardu szerokości; limity zostają
			opt := testRenderOpts()
			opt.WidthMM = width
			_, err := NewPDFRenderer(opt).PDFToZPL(context.Background(), genPDF(t, c.pages))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s, WidthMM=%d: err=%v, want %q", name, width, err, c.want)
			}
		}
	}
}
