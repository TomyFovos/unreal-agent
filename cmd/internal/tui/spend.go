package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/subagent"
	ledgerusage "github.com/unreallabsai/unreal-agent/harness/usage"
)

type spendStatus uint8

const (
	spendReady spendStatus = iota
	spendLoading
	spendUnavailable
)

type spendUpdate struct {
	at     time.Time
	rows   []ledgerusage.Spend
	status spendStatus
}

func startSpendWatch(parent context.Context, load func(context.Context) ([]ledgerusage.Spend, error)) (<-chan spendUpdate, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	updates := make(chan spendUpdate, 1)
	go watchSpend(ctx, load, updates)
	return updates, cancel
}

func watchSpend(ctx context.Context, load func(context.Context) ([]ledgerusage.Spend, error), updates chan<- spendUpdate) {
	for ctx.Err() == nil {
		rows, err := load(ctx)
		update := spendUpdate{rows: rows, at: time.Now()}
		if err != nil {
			update = spendUpdate{status: spendUnavailable}
		}
		select {
		case updates <- update:
		case <-ctx.Done():
			return
		}
		// Leave a full interval after each read, even when the ledger was slow.
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
}

func (u UIState) spendNotice() string {
	switch u.spendStatus {
	case spendLoading:
		return u.Theme.symbol("料金を集計中…", "Loading charges...")
	case spendUnavailable:
		if !slices.ContainsFunc(u.Spend, func(row ledgerusage.Spend) bool { return row.Today != nil }) {
			return u.Theme.symbol("料金を取得できません", "Charges unavailable")
		}
		format := "15:04:05"
		if !sameDisplayDate(u.spendUpdatedAt, u.Now) {
			format = "01/02 15:04:05"
		}
		return u.Theme.symbol("料金を更新できません。前回の値", "Charge update failed. Previous values") + " (" + displayTime(u.spendUpdatedAt, format) + ")"
	}
	return ""
}

func spendLine(row ledgerusage.Spend, theme Theme, day string) line {
	if row.Today == nil {
		return textLine(analysis.SubscriptionProviderName(ledgerusage.Label(row.Provider))+" "+theme.symbol("料金不明", "charge unknown"), meta)
	}
	rate := theme.symbol("—", "-")
	if row.Hourly != nil {
		rate = ledgerusage.Money(row.Currency, *row.Hourly, 1)
		if row.RatePartial {
			rate = "~" + rate
		}
	}
	today := ledgerusage.Money(row.Currency, *row.Today, 1)
	if row.TodayPartial {
		today += "+"
	}
	return textLine(analysis.SubscriptionProviderName(ledgerusage.Label(row.Provider))+" "+day+" "+today+theme.symbol(" · ", " / ")+rate+"/h", meta)
}

func (p *analysisPainter) charges(r *subagent.UsageReport) {
	p.section("Reported charges", "報告された課金")
	for _, summary := range r.All.ByProvider {
		p.add(analysis.SubscriptionProviderName(ledgerusage.Label(summary.Provider))+" · "+summary.DollarText(), strong)
		for _, group := range r.All.ByModelRole {
			if group.Provider != summary.Provider {
				continue
			}
			label := strings.Join([]string{ledgerusage.Label(group.Model), ledgerusage.Label(group.Role)}, " / ")
			if len(group.Charges) == 0 {
				p.add("  "+label+" · "+p.tr("charge unknown", "課金不明"), meta)
				continue
			}
			for _, amount := range group.Charges {
				source := p.tr("all sources", "全課金区分")
				if amount.BillingSource != "" {
					source = ledgerusage.Label(amount.BillingSource)
				}
				charged, perCall := p.tr("unknown", "不明"), p.tr("unknown", "不明")
				if amount.Charged.Value != nil {
					charged = ledgerusage.Money(amount.Currency, *amount.Charged.Value, 3)
					if group.ChargeUnknown > 0 {
						charged += "+"
					}
				}
				if rate := amount.PerCall(); rate != nil {
					perCall = ledgerusage.Money(amount.Currency, *rate, 6)
				}
				p.add(fmt.Sprintf("  %s · %s · %s · %s%s", label, source, charged, perCall, p.tr("/call", "/回")), normal)
			}
		}
		if slices.ContainsFunc(r.Allowances, func(a ledgerusage.Allowance) bool { return a.Provider == summary.Provider }) {
			continue
		}
		for _, spend := range r.Spend {
			if spend.Provider == summary.Provider && spend.Hourly != nil {
				text := ledgerusage.Money(spend.Currency, *spend.Hourly, 2)
				if spend.RatePartial {
					text += "+"
				}
				p.add("  EMA "+text+"/h", meta)
			}
		}
	}
	if len(r.All.ByProvider) == 0 {
		p.add(p.tr("Charge unknown", "課金不明"), meta)
	}
	p.blank()
}
