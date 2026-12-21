package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"github.com/unreallabsai/unreal-agent/harness/analysis"
	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/llm"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

func analysisExtensionRead(reader *analysis.TreeReader, sharedSubscription func() (llm.SubscriptionObservations, error)) func(context.Context, *host.Session, time.Time, []viewer.Row, viewer.AnalysisView) (jsontext.Value, error) {
	return func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (jsontext.Value, error) {
		data, err := reader.ReadScreen(ctx, owner.ID, now, rows, owner.ChildModelProgress, view)
		if err != nil {
			return nil, err
		}
		data = mergeSharedSubscription(data, sharedSubscription)
		if view.View == "Overview" || view.View == analysis.SubscriptionUsageView {
			data.Report.SubscriptionUsage = analysis.SubscriptionWindows(data.Subscription, now)
		}
		return json.Marshal(data)
	}
}

// mergeSharedSubscription folds allowance observations shared across Sessions
// and folders into the tree's own observations. A missing or failing supplier
// degrades to the tree observations so the read still answers.
func mergeSharedSubscription(data analysis.TreeData, sharedSubscription func() (llm.SubscriptionObservations, error)) analysis.TreeData {
	if sharedSubscription == nil {
		return data
	}
	shared, err := sharedSubscription()
	if err != nil || len(shared) == 0 {
		return data
	}
	merged := data.Subscription.Clone()
	merged.Merge(shared)
	data.Subscription = merged
	return data
}

func analysisExtensionExport(reader *analysis.TreeReader, sharedSubscription func() (llm.SubscriptionObservations, error)) func(context.Context, *host.Session, time.Time, []viewer.Row) (jsontext.Value, error) {
	return func(ctx context.Context, owner *host.Session, now time.Time, rows []viewer.Row) (jsontext.Value, error) {
		data, err := reader.ReadExport(ctx, owner.ID, now, rows, owner.ChildModelProgress)
		if err != nil {
			return nil, err
		}
		data = mergeSharedSubscription(data, sharedSubscription)
		data.Report.SubscriptionUsage = analysis.SubscriptionWindows(data.Subscription, now)
		return json.Marshal(data.Export())
	}
}

func remoteAnalysisScreen(remote viewer.Remote) func(context.Context, time.Time, []viewer.Row, viewer.AnalysisView) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row, view viewer.AnalysisView) (analysis.TreeData, error) {
		raw, err := remote.ReadAnalysis(ctx, now, rows, view)
		return decodeAnalysis(remote, raw, err, false)
	}
}

func remoteAnalysisExport(remote viewer.Remote) func(context.Context, time.Time, []viewer.Row) (analysis.TreeData, error) {
	return func(ctx context.Context, now time.Time, rows []viewer.Row) (analysis.TreeData, error) {
		raw, err := remote.ReadAnalysisExport(ctx, now, rows)
		return decodeAnalysis(remote, raw, err, true)
	}
}

func decodeAnalysis(remote viewer.Remote, raw jsontext.Value, err error, export bool) (analysis.TreeData, error) {
	if err != nil {
		return analysis.TreeData{}, err
	}
	var data analysis.TreeData
	if err := json.Unmarshal(raw, &data); err != nil || data.Report.Session != remote.ParentID || data.Report.Tree == nil || !export && data.Report.Dashboard == nil {
		return analysis.TreeData{}, &viewer.ExtensionError{Code: "invalid_reply"}
	}
	return data, nil
}
