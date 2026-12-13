package web

import (
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"plunder/internal/settings"
	"plunder/internal/store"
)

// The limit editor shows one row per stored limit field. For users each row inherits from the
// preset or overrides it (Custom); for presets each row is unlimited or set. Both submit the same
// form fields: <key>_mode = inherit|custom and <key> = value.
const (
	modeInherit = "inherit"
	modeCustom  = "custom"
)

const gib = 1 << 30

type limitsEditor struct {
	Preset     bool   // editing a preset rather than a user
	BaseName   string // preset the user inherits from; "" = none
	Fields     []limitField
	Upstreams  limitUpstreams
	Overrides  int
	HasQuota   bool // an effective quota exists, so the period matters
	ErrSummary bool
}

type limitField struct {
	Key, Label, Unit string
	Inherited        string // readable value of the layer below
	Custom           bool
	Value            string
	Err              string
	Integer          bool
	Select           bool // quota period
}

type limitUpstreams struct {
	Inherited string
	Custom    bool
	All       bool // custom: every upstream
	Choices   []upstreamChoice
	Err       string
}

type upstreamChoice struct {
	ID       int64
	Name     string
	Disabled bool
	Checked  bool
}

func upstreamName(u store.Upstream) string {
	if u.Label != "" {
		return u.Label
	}
	if p, err := url.Parse(u.URL); err == nil && p.Host != "" {
		return p.Host
	}
	return "Upstream " + strconv.FormatInt(u.ID, 10)
}

// newLimitsEditor shows own (the user's overrides, or a preset's limits) over base (the user's
// preset; empty for presets). Fields are custom exactly when own sets them.
func newLimitsEditor(preset bool, own, base store.Limits, baseName string, ups []store.Upstream) *limitsEditor {
	e := &limitsEditor{Preset: preset, BaseName: baseName}
	eff := own.Over(base)
	e.HasQuota = eff.QuotaBytes != nil
	intField := func(key, label string, ownV, baseV *int) limitField {
		f := limitField{Key: key, Label: label, Integer: true, Inherited: "Unlimited", Custom: ownV != nil}
		if baseV != nil {
			f.Inherited = strconv.Itoa(*baseV)
		}
		if v := cmpOr(ownV, baseV); v != nil {
			f.Value = strconv.Itoa(*v)
		}
		return f
	}
	e.Fields = append(e.Fields,
		intField("streams", "Concurrent streams", own.MaxStreams, base.MaxStreams),
		intField("torrents", "Concurrent torrents", own.MaxTorrents, base.MaxTorrents))

	bw := limitField{Key: "bandwidth", Label: "Shared bandwidth", Unit: "Mbps", Inherited: "Unlimited", Custom: own.BandwidthMbps != nil}
	if base.BandwidthMbps != nil {
		bw.Inherited = formatNum(*base.BandwidthMbps) + " Mbps"
	}
	if v := cmpOr(own.BandwidthMbps, base.BandwidthMbps); v != nil {
		bw.Value = formatNum(*v)
	}
	quota := limitField{Key: "quota", Label: "Data quota", Unit: "GB", Inherited: "Unlimited", Custom: own.QuotaBytes != nil}
	if base.QuotaBytes != nil {
		quota.Inherited = settings.FormatSize(*base.QuotaBytes)
	}
	if v := cmpOr(own.QuotaBytes, base.QuotaBytes); v != nil {
		quota.Value = formatNum(float64(*v) / gib)
	}
	period := limitField{Key: "period", Label: "Quota period", Select: true, Inherited: "Month", Custom: own.QuotaPeriod != nil, Value: string(store.Month)}
	if base.QuotaPeriod != nil {
		period.Inherited = periodLabel(*base.QuotaPeriod)
	}
	if v := cmpOr(own.QuotaPeriod, base.QuotaPeriod); v != nil {
		period.Value = string(*v)
	}
	e.Fields = append(e.Fields, bw, quota, period)

	e.Upstreams = limitUpstreams{Inherited: "All", Custom: own.Upstreams != nil}
	selected := cmpOr(own.Upstreams, base.Upstreams)
	if base.Upstreams != nil && len(*base.Upstreams) > 0 {
		var names []string
		for _, u := range ups {
			if slices.Contains(*base.Upstreams, u.ID) {
				names = append(names, upstreamName(u))
			}
		}
		e.Upstreams.Inherited = strings.Join(names, ", ")
		if e.Upstreams.Inherited == "" {
			e.Upstreams.Inherited = "None"
		}
	}
	e.Upstreams.All = selected == nil || len(*selected) == 0
	if preset && own.Upstreams != nil && len(*own.Upstreams) == 0 {
		e.Upstreams.Custom = false
	}
	for _, u := range ups {
		e.Upstreams.Choices = append(e.Upstreams.Choices, upstreamChoice{
			ID: u.ID, Name: upstreamName(u), Disabled: !u.Enabled,
			Checked: selected != nil && slices.Contains(*selected, u.ID),
		})
	}
	e.count()
	return e
}

func cmpOr[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

func (e *limitsEditor) count() {
	e.Overrides = 0
	for _, f := range e.Fields {
		if f.Custom {
			e.Overrides++
		}
	}
	if e.Upstreams.Custom {
		e.Overrides++
	}
}

// keepForm carries the submitted choices into a re-rendered editor (after an error, or when the
// preset changed in the preview), so no edit is lost.
func (e *limitsEditor) keepForm(f url.Values, errs map[string]string) {
	for i := range e.Fields {
		fl := &e.Fields[i]
		fl.Custom = f.Get(fl.Key+"_mode") == modeCustom
		if fl.Custom || strings.TrimSpace(f.Get(fl.Key)) != "" {
			fl.Value = strings.TrimSpace(f.Get(fl.Key))
		}
		fl.Err = errs[fl.Key]
	}
	u := &e.Upstreams
	u.Custom = f.Get("upstreams_mode") == modeCustom
	u.All = f.Get("upstreams_scope") != "selected"
	if e.Preset {
		u.Custom = !u.All
	}
	ids := f["upstream"]
	for i := range u.Choices {
		u.Choices[i].Checked = slices.Contains(ids, strconv.FormatInt(u.Choices[i].ID, 10))
	}
	u.Err = errs["upstreams"]
	e.ErrSummary = len(errs) > 0
	e.count()
}

// parseLimits reads the editor's form. Inherited (or unlimited) fields stay nil whatever value
// their hidden input still holds.
func parseLimits(f url.Values, preset bool) (store.Limits, map[string]string) {
	var l store.Limits
	errs := map[string]string{}
	custom := func(k string) bool { return f.Get(k+"_mode") == modeCustom }
	val := func(k string) string { return strings.TrimSpace(f.Get(k)) }
	positiveInt := func(k string) *int {
		if !custom(k) {
			return nil
		}
		n, err := strconv.Atoi(val(k))
		if err != nil || n < 1 {
			errs[k] = "Whole number, at least 1."
			return nil
		}
		return &n
	}
	l.MaxStreams = positiveInt("streams")
	l.MaxTorrents = positiveInt("torrents")
	if custom("bandwidth") {
		v, err := strconv.ParseFloat(val("bandwidth"), 64)
		if err != nil || !(v > 0) || math.IsInf(v, 0) {
			errs["bandwidth"] = "Mbps, more than 0."
		} else {
			l.BandwidthMbps = &v
		}
	}
	if custom("quota") {
		v, err := strconv.ParseFloat(val("quota"), 64)
		if err != nil || !(v > 0) || v*gib >= math.MaxInt64 {
			errs["quota"] = "GB, more than 0."
		} else {
			b := int64(math.Round(v * gib))
			l.QuotaBytes = &b
		}
	}
	if custom("period") {
		switch p := store.Period(val("period")); p {
		case store.Day, store.Week, store.Month:
			l.QuotaPeriod = &p
		default:
			errs["period"] = "Choose day, week or month."
		}
	}
	// Presets choose All (nil: no restriction) or Selected; users first choose Inherit or Custom,
	// where Custom All is an empty list that lifts the preset's restriction.
	if preset || custom("upstreams") {
		if f.Get("upstreams_scope") == "selected" {
			ids := []int64{}
			for _, s := range f["upstream"] {
				if id, err := strconv.ParseInt(s, 10, 64); err == nil && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
			if len(ids) == 0 {
				errs["upstreams"] = "Select one or choose All."
			} else {
				l.Upstreams = &ids
			}
		} else if !preset {
			l.Upstreams = &[]int64{}
		}
	}
	return l, errs
}

// describeLimits summarizes limits in a few words for lists.
func describeLimits(l store.Limits, ups []store.Upstream) []string {
	var out []string
	if l.MaxStreams != nil {
		out = append(out, plural(*l.MaxStreams, "stream", "streams"))
	}
	if l.MaxTorrents != nil {
		out = append(out, plural(*l.MaxTorrents, "torrent", "torrents"))
	}
	if l.BandwidthMbps != nil {
		out = append(out, formatNum(*l.BandwidthMbps)+" Mbps")
	}
	if l.QuotaBytes != nil {
		p := store.Month
		if l.QuotaPeriod != nil {
			p = *l.QuotaPeriod
		}
		out = append(out, settings.FormatSize(*l.QuotaBytes)+" per "+strings.ToLower(periodLabel(p)))
	}
	if l.Upstreams != nil && len(*l.Upstreams) > 0 {
		var names []string
		for _, u := range ups {
			if slices.Contains(*l.Upstreams, u.ID) {
				names = append(names, upstreamName(u))
			}
		}
		out = append(out, "Only "+strings.Join(names, ", "))
	}
	return out
}
