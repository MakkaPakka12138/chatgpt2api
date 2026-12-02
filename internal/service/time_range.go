package service

import (
	"errors"
	"strings"
	"time"
)

// TimeRange 是浏览器按本地日期换算出的 UTC 时间范围：包含 Start，不包含 End，
// 因此支持夏令时导致的 23/25 小时日期。
type TimeRange struct {
	Start *time.Time
	End   *time.Time
}

// ParseTimeRange 解析 start_at / end_before；两者都必须带时区。
func ParseTimeRange(startAt string, endBefore string) (TimeRange, error) {
	result := TimeRange{}
	parse := func(value string) (*time.Time, error) {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, nil
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil, errors.New("时间范围必须是包含时区的 ISO 时间")
		}
		parsed = parsed.UTC()
		return &parsed, nil
	}
	var err error
	if result.Start, err = parse(startAt); err != nil {
		return result, err
	}
	if result.End, err = parse(endBefore); err != nil {
		return result, err
	}
	if result.Start != nil && result.End != nil && !result.Start.Before(*result.End) {
		return result, errors.New("开始时间必须早于结束时间")
	}
	return result, nil
}

// parseServerTime 解析服务器记录的时间；历史记录没有时区时按 UTC 处理
// （原部署容器一直使用 UTC），带 Z 或偏移的时间保留原本代表的时刻。
func parseServerTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC(), true
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04:05.999999999"} {
		if parsed, err := time.ParseInLocation(layout, value, time.UTC); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

func (r TimeRange) Empty() bool { return r.Start == nil && r.End == nil }

func (r TimeRange) Contains(value string) bool {
	if r.Empty() {
		return true
	}
	instant, ok := parseServerTime(value)
	if !ok {
		return false
	}
	return (r.Start == nil || !instant.Before(*r.Start)) && (r.End == nil || instant.Before(*r.End))
}
