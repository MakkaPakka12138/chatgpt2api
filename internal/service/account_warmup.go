package service

import (
	"hash/fnv"
	"time"

	"github.com/basketikun/chatgpt2api/internal/repository"
)

// accountWarmupUntil 返回托管注册的新账号静置期结束时间。每个账号的静置时长在设置区间内按邮箱
// 取一个固定值（不随每次检查或重启变化）；手动导入的账号和关闭静置期（上限为 0）时没有静置期。
func (s *AccountService) accountWarmupUntil(account repository.Account) (time.Time, bool) {
	if account.RegistrationRequestID == nil || *account.RegistrationRequestID == "" || account.Email == nil {
		return time.Time{}, false
	}
	settings := s.proxy.config.Registration.Normalized()
	low, high := settings.NewAccountWarmupMinSeconds, settings.NewAccountWarmupMaxSeconds
	if high <= 0 {
		return time.Time{}, false
	}
	created, ok := parseAccountTime(&account.CreatedAt)
	if !ok {
		return time.Time{}, false
	}
	hash := fnv.New32a()
	hash.Write([]byte(*account.Email))
	seconds := low + int(hash.Sum32()%uint32(high-low+1))
	return created.Add(time.Duration(seconds) * time.Second), true
}

// accountWarming 判断账号是否还在入池静置期内：静置期内不派生图或对话任务，补号仍把它算作即将可用。
func (s *AccountService) accountWarming(account repository.Account, now time.Time) bool {
	until, ok := s.accountWarmupUntil(account)
	return ok && now.Before(until)
}
