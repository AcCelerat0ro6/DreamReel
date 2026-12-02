package vectoroutbox

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

const Format = "f64le-v1"

type Event struct {
	ID            uint64    `json:"event_id" gorm:"primaryKey"`
	VideoID       int64     `json:"video_id"`
	Model         string    `json:"model" gorm:"size:64;not null"`
	Format        string    `json:"cache_format" gorm:"size:24;not null"`
	Cause         string    `json:"cause" gorm:"size:32;not null"`
	Attempts      int       `json:"-"`
	NextAttemptAt time.Time `json:"-" gorm:"precision:3;not null;index;default:CURRENT_TIMESTAMP(3)"`
	CreatedAt     time.Time `json:"-" gorm:"precision:3;index;autoCreateTime:false;default:CURRENT_TIMESTAMP(3)"`
}

func (Event) TableName() string { return "video_vector_invalidation_outbox" }

type AfterCommit func(context.Context, Event)

// Record runs inside the business transaction. A committed row survives both a
// process crash and broker downtime. Successful delivery removes it.
func Record(tx *gorm.DB, videoID int64, model, cause string) (Event, error) {
	event := Event{VideoID: videoID, Model: model, Format: Format, Cause: cause}
	err := tx.Create(&event).Error
	return event, err
}

type Relay struct {
	DB         *gorm.DB
	Invalidate func(context.Context, Event) error
}

// Try uses the same claim as the background poller. attempts fences acknowledgments
// from an expired claimant; next_attempt_at doubles as the claim expiry.
func (r Relay) Try(parent context.Context, e Event) {
	ctx, cancel := context.WithTimeout(parent, 750*time.Millisecond)
	defer cancel()
	claim := r.DB.WithContext(ctx).Model(&Event{}).
		Where("id = ? AND attempts = ? AND next_attempt_at <= CURRENT_TIMESTAMP(3)", e.ID, e.Attempts).
		Updates(map[string]any{"attempts": e.Attempts + 1, "next_attempt_at": gorm.Expr("DATE_ADD(CURRENT_TIMESTAMP(3), INTERVAL 10 SECOND)")})
	if claim.Error != nil {
		zap.L().Warn("claim vector invalidation", zap.Error(claim.Error))
		return
	}
	if claim.RowsAffected == 0 {
		return
	}
	e.Attempts++
	err := r.Invalidate(ctx, e)
	// A timeout during send must still leave a retryable row.
	finish, stop := context.WithTimeout(context.WithoutCancel(parent), 250*time.Millisecond)
	defer stop()
	row := r.DB.WithContext(finish).Where("id = ? AND attempts = ?", e.ID, e.Attempts)
	if err == nil {
		err = row.Delete(&Event{}).Error
	} else {
		delay := 1 << min(e.Attempts, 6)
		retry := row.Model(&Event{}).Update("next_attempt_at", gorm.Expr("TIMESTAMPADD(SECOND, ?, CURRENT_TIMESTAMP(3))", delay))
		err = errors.Join(err, retry.Error)
	}
	if err != nil {
		zap.L().Warn("vector invalidation pending", zap.Uint64("event_id", e.ID), zap.Error(err))
	}
}

func (r Relay) Run(ctx context.Context, oldestAge func(float64)) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var rows []Event
		err := r.DB.WithContext(ctx).Where("format = ? AND next_attempt_at <= CURRENT_TIMESTAMP(3)", Format).Order("next_attempt_at, id").Limit(64).Find(&rows).Error
		if err != nil {
			if ctx.Err() == nil {
				zap.L().Warn("poll vector outbox", zap.Error(err))
			}
			continue
		}
		var age float64
		if err := r.DB.WithContext(ctx).Model(&Event{}).Select("COALESCE(TIMESTAMPDIFF(SECOND, MIN(created_at), CURRENT_TIMESTAMP), 0)").Scan(&age).Error; err == nil {
			oldestAge(max(0, age))
		}
		for _, e := range rows {
			if ctx.Err() != nil {
				return
			}
			r.Try(ctx, e)
		}
	}
}
