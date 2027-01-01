package api

import (
	"log/slog"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// explainingPlatform has words of its own for a person who comes back without a code.
type explainingPlatform struct{ connectablePlatform }

func (*explainingPlatform) ExplainRefusal(code string) string {
	if code == "access_denied" {
		return "Bạn chưa cấp quyền cho PostPilot."
	}
	return "TestPlat chưa chấp nhận kết nối. Thử lại."
}

func TestAPlatformExplainsItsRefusals(t *testing.T) {
	for query, want := range map[string]string{
		"error=access_denied":                       "Bạn chưa cấp quyền cho PostPilot.",
		"error=something&error_description=call+us": "TestPlat chưa chấp nhận kết nối. Thử lại.",
	} {
		f := newPlatformFixture(t)
		registry, err := domain.NewPublisherRegistry(&explainingPlatform{})
		if err != nil {
			t.Fatal(err)
		}
		f.s.registry, f.s.logger = registry, slog.New(slog.DiscardHandler)
		wantRedirect(t, f.finish(t, "testplat", query, f.begin(t)), connectFailure(want))
	}
}
