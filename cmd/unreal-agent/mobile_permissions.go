//go:build linux || darwin

package main

import (
	"context"
	"errors"

	"github.com/unreallabsai/unreal-agent/harness/host"
	"github.com/unreallabsai/unreal-agent/harness/permission"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore"
)

// mobilePermissionWatch は表示が持つ watch 1つ（4.1）。接続と、開いたときの世代を持つ。
type mobilePermissionWatch struct {
	connection permission.ControlConnection
	generation string
}

// mobilePermissionHost は承認とモードの変更で使う、Host とのやりとり（9章）。
// 表示の購読では操作権を奪わない。権限版と操作の検証と引き継ぎは Host が一括で行う。
type mobilePermissionHost interface {
	Inspect(ctx context.Context, id session.ID, after sessionstore.Sequence, limit int) (host.View, error)
	ObservePermissions(ctx context.Context, id session.ID, generation string) (permission.ControlConnection, error)
}

// mobileOpenWatch は新しい watch を開いて、持っているものと置き換える（4.2）。
// 開けなければエラーを返し、いまの watch はそのまま残す。
func mobileOpenWatch(view *mobileView, generation string) (*mobilePermissionWatch, error) {
	connection, err := view.permissions.ObservePermissions(view.ctx, view.name, generation)
	if err != nil {
		return nil, err
	}
	// 置き換えは表示の排他の中で行う。承認とモードの変更が同時に来ても、
	// 持つ watch は1つになる（4.2、9章）。
	next := &mobilePermissionWatch{connection: connection, generation: generation}
	view.mu.Lock()
	if err := view.ctx.Err(); err != nil {
		view.mu.Unlock()
		mobileCloseWatch(next)
		return nil, err
	}
	previous := view.watch
	view.watch = next
	view.mu.Unlock()
	// 閉じるのは排他の外で、待たされる相手を表示のロックに繋がない。
	mobileCloseWatch(previous)
	// 持っている間、届いた状態を読み続ける（4.4）。
	go view.followWatch(next)
	return next, nil
}

func mobileWatchError(err error, fallback string) mobileNoticeReply {
	if errors.Is(err, errors.ErrUnsupported) {
		return mobileNotice(mobileLevelError, "この Host は複数端末での権限操作に対応していません。Host を更新してください", false)
	}
	return mobileNotice(mobileLevelError, fallback, false)
}

// mobileCloseWatch は watch の接続を閉じる（4.3）。
func mobileCloseWatch(watch *mobilePermissionWatch) {
	if watch != nil && watch.connection.Cancel != nil {
		watch.connection.Cancel()
	}
}

// followWatch は、1つの watch が届けた状態を表示に採る（4.4）。接続が終わったら
// その watch を捨てる。自分から開き直すことはない（4.3）。
func (v *mobileView) followWatch(watch *mobilePermissionWatch) {
	v.adoptWatch(watch, watch.connection.Initial)
	updates := watch.connection.Updates
	if updates == nil {
		// 状態を運ばない watch は、最初の状態だけを持つ（4.4）。
		return
	}
	defer v.dropWatch(watch)
	for {
		select {
		case state, ok := <-updates:
			if !ok {
				return
			}
			v.adoptWatch(watch, state)
		case <-v.ctx.Done():
			return
		}
	}
}

// adoptWatch は、watch が届けた状態を採る（4.4）。段階2の仕様書の7.4 と同じ規則で、
// 表示の世代と同じで、版番号が新しいときだけ採る。古い版は無視する。
func (v *mobileView) adoptWatch(watch *mobilePermissionWatch, state permission.ModeSnapshot) {
	snapshot := v.take()
	if snapshot.Generation == "" {
		// 表示がまだ世代を採っていない（7.1）。比べるものが無いので採らない。
		return
	}
	if snapshot.Generation != watch.generation {
		// 表示はもう別の世代を映している。この watch は使わないので捨てて閉じる（4.3）。
		v.dropWatch(watch)
		return
	}
	v.mu.Lock()
	adopt := v.watch == watch && state.Revision > snapshot.Permissions.Revision
	if adopt && v.adopted.generation == snapshot.Generation && state.Revision <= v.adopted.state.Revision {
		// 同じ世代の、もっと新しい状態をすでに持っている（7.4）。
		adopt = false
	}
	if adopt {
		v.adopted = mobileAdopted{generation: snapshot.Generation, state: state}
	}
	v.mu.Unlock()
	if adopt {
		// 作り直しは、7.3 のまとめた方が行う。
		v.markChanged()
	}
}

// dropWatch は、表示が持っている watch を捨てて閉じる（4.3）。持っていたものが
// 別のものに置き換わっていれば、何もしない。
func (v *mobileView) dropWatch(watch *mobilePermissionWatch) {
	v.mu.Lock()
	held := v.watch == watch
	if held {
		v.watch = nil
	}
	v.mu.Unlock()
	if held {
		mobileCloseWatch(watch)
	}
}

// dropStaleWatch は、表示の世代が持っている watch の世代と変わったら、その watch を
// 捨てて閉じる（4.3）。pollApprovals が世代を採ったときにも使う。
func (v *mobileView) dropStaleWatch(generation string) {
	if generation == "" {
		// 表示がまだ世代を採っていない（7.1）。
		return
	}
	v.mu.Lock()
	watch := v.watch
	if watch == nil || watch.generation == generation {
		v.mu.Unlock()
		return
	}
	v.watch = nil
	v.mu.Unlock()
	mobileCloseWatch(watch)
}
