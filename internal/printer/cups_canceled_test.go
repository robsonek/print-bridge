package printer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenPrinting/goipp"
)

// Backend, który rezygnuje z joba (CUPS_BACKEND_CANCEL), daje w cupsd stan
// canceled z powodem canceled-at-device (zmierzone na cups 2.4.10). To
// przerwanie druku, nie anulowanie przez człowieka.
func TestJobStateCanceledAtDeviceIsAborted(t *testing.T) {
	for reason, want := range map[string]int{
		"canceled-at-device":   JobAborted,
		"job-canceled-by-user": JobCanceled,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			m := goipp.NewResponse(goipp.DefaultVersion, goipp.StatusOk, 1)
			m.Operation.Add(goipp.MakeAttribute("attributes-charset", goipp.TagCharset, goipp.String("utf-8")))
			m.Operation.Add(goipp.MakeAttribute("attributes-natural-language", goipp.TagLanguage, goipp.String("en")))
			m.Job.Add(goipp.MakeAttribute("job-state", goipp.TagEnum, goipp.Integer(JobCanceled)))
			m.Job.Add(goipp.MakeAttribute("job-state-reasons", goipp.TagKeyword, goipp.String(reason)))
			b, err := m.EncodeBytes()
			if err != nil {
				t.Error(err)
			}
			_, _ = w.Write(b)
		}))
		c := NewCUPSClient("q")
		c.ippURL = srv.URL
		if got, err := c.JobState(context.Background(), 7); err != nil || got != want {
			t.Errorf("%s: stan = %d err=%v, want %d", reason, got, err, want)
		}
		srv.Close()
	}
}
