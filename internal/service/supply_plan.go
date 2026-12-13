package service

import (
	"context"
	"slices"
	"time"
)

// supplyAccount 是按需补号计算时一个现有账号的可用情况。
type supplyAccount struct {
	// Images 剩余出图额度
	Images int
	// Uploads 剩余上传次数；-1 表示未知（按足够处理）
	Uploads int
	// Missing[i] 是为第 i 组需求还要上传的参考图张数（已缓存的不计）
	Missing []int
}

// imagePlan 是按需补号的计算结果。
type imagePlan struct {
	// ShortfallImages 现有账号接不住的图片数
	ShortfallImages int
	// AccountsNeeded 补足缺口需要新建的账号数
	AccountsNeeded int
}

// planImageAccounts 逐组计算按需补号的缺口：
//  1. 先用现有账号填补每组需求：账号要么已缓存该组参考图，要么剩余上传次数够传完缺的那几张；
//     同一个账号的出图额度和上传次数在各组之间共享、逐组扣减；
//  2. 现有账号接不住的部分按新号的出图额度（newImages）和上传次数（newUploads）估算：
//     每个新号服务一组都要先上传该组参考图，上传次数用完就不能再接新的商品。
func planImageAccounts(groups []DemandGroup, accounts []supplyAccount, newImages int, newUploads int) imagePlan {
	newImages, newUploads = max(1, newImages), max(1, newUploads)
	pool := make([]supplyAccount, len(accounts))
	copy(pool, accounts)
	plan := imagePlan{}
	type virtual struct{ images, uploads int }
	fresh := []virtual{}
	for index, group := range groups {
		need := group.Images
		if need <= 0 {
			continue
		}
		for accountIndex := range pool {
			account := &pool[accountIndex]
			if need == 0 {
				break
			}
			if account.Images <= 0 {
				continue
			}
			cost := 0
			if index < len(account.Missing) {
				cost = account.Missing[index]
			}
			if account.Uploads >= 0 && account.Uploads < cost {
				continue
			}
			take := min(account.Images, need)
			account.Images -= take
			if account.Uploads >= 0 {
				account.Uploads -= cost
			}
			need -= take
		}
		if need == 0 {
			continue
		}
		plan.ShortfallImages += need
		// 参考图多于新号上传次数时，按服务层的兜底规则只上传能传的部分
		cost := min(len(uniqueDigests(group.Digests)), newUploads)
		for accountIndex := range fresh {
			account := &fresh[accountIndex]
			if need == 0 {
				break
			}
			if account.images <= 0 || account.uploads < cost {
				continue
			}
			take := min(account.images, need)
			account.images -= take
			account.uploads -= cost
			need -= take
		}
		for need > 0 {
			take := min(newImages, need)
			fresh = append(fresh, virtual{images: newImages - take, uploads: newUploads - cost})
			need -= take
		}
	}
	plan.AccountsNeeded = len(fresh)
	return plan
}

func uniqueDigests(digests []string) []string {
	result := make([]string, 0, len(digests))
	for _, digest := range digests {
		if digest != "" && !slices.Contains(result, digest) {
			result = append(result, digest)
		}
	}
	return result
}

// ImageSupplyAccounts 返回按需补号计算用的现有网页端账号：排除生图限流暂停中的账号，
// 上传冷却中的账号视为剩余上传次数为 0，并按各组参考图计算还要上传几张。
func (s *AccountService) ImageSupplyAccounts(ctx context.Context, groups []DemandGroup) ([]supplyAccount, error) {
	routes := []string{"web"}
	candidates, err := s.repo.ImageCandidates(ctx, routes, nil, nil, false)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	result := make([]supplyAccount, 0, len(candidates))
	for _, account := range candidates {
		if imageBlocked(account, now) || account.Quota <= 0 {
			continue
		}
		item := supplyAccount{Images: account.Quota, Uploads: -1, Missing: make([]int, len(groups))}
		if needsWebUpload(account, routes) {
			if _, blocked := uploadBlocked(account, now); blocked {
				item.Uploads = 0
			} else if remaining := uploadRemaining(account, now); remaining != nil {
				// 扣掉其他任务选中后预留、还没上传的参考图
				s.uploadMu.Lock()
				item.Uploads = max(0, *remaining-s.outstandingHoldsLocked(*account.Email))
				s.uploadMu.Unlock()
			}
			for index, group := range groups {
				item.Missing[index] = s.refs.Missing(*account.Email, group.Digests)
			}
		}
		result = append(result, item)
	}
	return result, nil
}
