package filesvc

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// RecordParse 记录文本解析结果
func (s *Store) RecordParse(fileRef, encoding string, parseErr error) error {
	if !fileRefPattern.MatchString(fileRef) {
		return ErrInvalidRef
	}
	state := "ready"
	message := ""
	if parseErr != nil {
		state = "failed"
		message = strings.TrimSpace(parseErr.Error())
		if len(message) > 2000 {
			message = message[:2000]
		}
	}
	now := nowSeconds()
	var existing Parse
	err := s.db.First(&existing, "file_ref = ?", fileRef).Error
	if err == nil &&
		existing.ParserVersion == "text-v1" &&
		existing.Encoding == encoding &&
		existing.State == state &&
		existing.Error == message &&
		(state == "ready" || now-existing.UpdatedAt < parseRefreshIntervalSeconds) {
		return nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("查询文本解析状态失败: %w", err)
	}
	parse := Parse{
		FileRef: fileRef, ParserVersion: "text-v1", Encoding: encoding,
		State: state, Error: message, UpdatedAt: now,
	}
	if err := s.db.Save(&parse).Error; err != nil {
		return fmt.Errorf("记录文本解析状态失败: %w", err)
	}
	return nil
}
