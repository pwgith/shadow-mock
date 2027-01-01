package allowance_test

import (
	"testing"

	"github.com/pwgith/shadow-mock/internal/allowance"
	"github.com/pwgith/shadow-mock/internal/allowance/allowancetest"
	"github.com/pwgith/shadow-mock/internal/clock"
	"github.com/pwgith/shadow-mock/internal/ids"
	"github.com/pwgith/shadow-mock/internal/tenant"
)

type fake struct{ m *allowance.Memory }

func (f fake) Org(_ *testing.T, billingDay, teams int) (tenant.ID, []string) {
	org := tenant.ID(ids.NewUUID())
	made := make([]string, teams)
	for i := range made {
		made[i] = ids.NewUUID()
	}
	f.m.AddOrg(org, allowance.OrgPlan{BillingDay: billingDay, Allowances: allowancetest.Allowances(), Teams: made})
	return org, made
}

func (f fake) Limit(_ *testing.T, org tenant.ID, s allowance.LimitSetting) { f.m.SetLimit(org, s) }

func (f fake) Counter(app string, clk clock.Clock) allowance.Counter { return f.m.Counter(app, clk) }

func TestMemoryCounter(t *testing.T) {
	t.Parallel()
	allowancetest.Run(t, fake{allowance.NewMemory()})
}
