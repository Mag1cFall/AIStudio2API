package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// upstreamEntityNotFound 判断上游以 404 NOT_FOUND 拒绝绑定模型的生成请求，WAA 运行态的 404 除外
func upstreamEntityNotFound(err error) bool {
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) || rpcError.StatusCode != http.StatusNotFound || rpcError.Code != 5 || aistudio.DefinitiveWAARuntimeFailure(err) {
		return false
	}
	switch rpcError.Method {
	case "GenerateContent", "CreateInteraction", "CreateInteractionStream":
		return true
	}
	return false
}

// catalogReloads 记录各账户进行中的目录重载，键为账户 ID，同一账户同时只重新载入一次页面
var catalogReloads sync.Map

// catalogReload 是一次进行中的账户目录重载，done 关闭后 err 为结果
type catalogReload struct {
	done chan struct{}
	err  error
}

// reloadAccountCatalog 重新载入账户页面同步目录，同一账户已有重载在进行时等它完成
func (service *trackedService) reloadAccountCatalog(ctx context.Context, accountID string) error {
	call := &catalogReload{done: make(chan struct{})}
	if existing, running := catalogReloads.LoadOrStore(accountID, call); running {
		call = existing.(*catalogReload)
	} else {
		go func() {
			_, call.err = service.refreshAccountModelCatalog(service.lifecycle, accountID, true)
			catalogReloads.Delete(accountID)
			close(call.done)
		}()
	}
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// modelRemoved 在上游对生成请求返回 404 NOT_FOUND 时重新载入该账户与其余启用、空闲、仍列出该模型且本次请求未试过的账户的页面同步目录，
// 它们刷新后都不再列出该模型、且没有正忙的可用账户仍列出它时返回 true；任一账户刷新后仍列出时立即返回 false，正忙与已试过的账户在后台重载目录
func (service *trackedService) modelRemoved(ctx context.Context, accountID string, modelID string, err error, attempted map[string]struct{}) bool {
	if ctx.Err() != nil || !upstreamEntityNotFound(err) {
		return false
	}
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	states := map[string]aistudio.AccountStatus{}
	for _, status := range service.pool.Status() {
		states[status.ID] = status
	}
	idle, background := []string{accountID}, []string(nil)
	busyListing := false
	for _, id := range service.pool.AccountsListingModel(modelID) {
		status := states[id]
		_, tried := attempted[id]
		switch {
		case id == accountID || !status.Enabled || status.State != aistudio.AccountReady && status.State != aistudio.AccountBusy:
		case status.State == aistudio.AccountReady && !tried:
			idle = append(idle, id)
		default:
			background = append(background, id)
			busyListing = busyListing || !tried
		}
	}
	if busyListing {
		idle, background = nil, append(background, idle...)
	}
	apply := func() {
		service.modelSyncMu.Lock()
		service.applyCachedModelCatalog()
		service.modelSyncMu.Unlock()
	}
	results := make(chan bool, len(idle))
	var reloads sync.WaitGroup
	for _, id := range idle {
		reloads.Go(func() { results <- service.reloadAccountCatalog(service.lifecycle, id) == nil && !service.pool.AccountListsModel(id, modelID) })
	}
	for _, id := range background {
		reloads.Go(func() { _ = service.reloadAccountCatalog(service.lifecycle, id) })
	}
	go func() {
		reloads.Wait()
		apply()
	}()
	if busyListing {
		return false
	}
	for range idle {
		select {
		case gone := <-results:
			if !gone {
				return false
			}
		case <-ctx.Done():
			return false
		}
	}
	apply()
	return true
}
