package tui

import (
	"context"
	"errors"

	"github.com/unreallabsai/unreal-agent/harness/provider"
	"github.com/unreallabsai/unreal-agent/harness/viewer"
)

// Deletion belongs to the local managed launcher. Never transmit the choice
// through a session command or call a remote provider's account API.
type connectionRemover interface {
	RemoveConnection(context.Context, provider.Compatible) error
}

func (f *loginFlow) removeConnection(ctx context.Context, c Config, s Snapshot, u *UIState, display *displayState) error {
	store, ok := c.Connections.(connectionRemover)
	if !ok || f.stage != loginDelete || f.profile == nil {
		return errors.New("接続設定を開き直してください")
	}
	selected, err := f.profile.Selection()
	if err != nil {
		return errors.New("接続設定を開き直してください")
	}
	id := selected.Provider
	if s.Selection != nil && s.Selection.Provider == id || s.PendingSelection != nil && s.PendingSelection.Provider == id {
		return errors.New("メインで使用中です。/model で別の接続先に切り替えてください")
	}
	for _, row := range u.Viewer.Rows {
		if row.Runtime == viewer.RuntimeRunning && row.Finish == nil && row.End == nil && row.Selection != nil && row.Selection.Provider == id {
			return errors.New("作業中のエージェントが使用しています。終了後に削除してください")
		}
	}
	if err := store.RemoveConnection(ctx, *f.profile); err != nil {
		return err
	}
	// Rebuild from disk so neither a cached catalog nor the parent picker can
	// navigate back to a removed connection. Shared model names stay intact.
	f.reset()
	*f = *newLogin(c.Connections)
	f.picker.Hint = "接続先を削除しました"
	next := *display
	if c.DisplayFile != "" {
		next = loadDisplay(c.DisplayFile)
	}
	if next.invalid != "" {
		f.picker.Hint = "接続先を削除しました。表示設定を確認してください"
		return nil
	}
	if next.routeMark(id) != "" {
		if _, err := next.setRouteMark(c.DisplayFile, id, ""); err != nil {
			f.picker.Hint = "接続先を削除しましたが、印の削除を保存できませんでした"
		}
	}
	*display = next
	u.displayNames, u.displayRouteMarks, u.splitConfig = next.config.ModelNames, next.config.RouteMarks, next.config
	return nil
}
