package option

import (
	"context"
	"testing"
	"time"

	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing/common/json"

	"github.com/stretchr/testify/require"
)

func TestDNSRuleActionRespondUnmarshalJSON(t *testing.T) {
	t.Parallel()

	var action DNSRuleAction
	err := json.UnmarshalContext(context.Background(), []byte(`{"action":"respond"}`), &action)
	require.NoError(t, err)
	require.Equal(t, C.RuleActionTypeRespond, action.Action)
	require.Equal(t, DNSRouteActionOptions{}, action.RouteOptions)
}

func TestDNSRuleActionRespondRejectsUnknownFields(t *testing.T) {
	t.Parallel()

	var action DNSRuleAction
	err := json.UnmarshalContext(context.Background(), []byte(`{"action":"respond","disable_cache":true}`), &action)
	require.ErrorContains(t, err, "unknown field")
}

func TestRouteFallbackDelayAcceptsDurationAndLegacyNanoseconds(t *testing.T) {
	for _, input := range []string{`"300ms"`, "300000000"} {
		var action RouteOptionsActionOptions
		err := json.Unmarshal([]byte(`{"fallback_delay":`+input+"}"), &action)
		require.NoError(t, err)
		require.Equal(t, 300*time.Millisecond, time.Duration(action.FallbackDelay))
	}
}
