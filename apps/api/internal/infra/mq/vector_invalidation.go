package mq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"DreamReel/internal/infra/config"
	"DreamReel/internal/infra/persistence/vectoroutbox"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.uber.org/zap"
)

const invalidationRouting = "video.vector.invalidated"

// A dedicated reconnecting connection keeps ephemeral L1 subscriptions and
// publisher confirms independent of the application's work queues.
type VectorBroadcast struct {
	cfg      config.RabbitMQConfig
	requests chan vectorPublication
}

type vectorPublication struct {
	ctx   context.Context
	event vectoroutbox.Event
	done  chan error
}

func NewVectorBroadcast(cfg config.RabbitMQConfig) *VectorBroadcast {
	return &VectorBroadcast{cfg: normalizeRabbitMQConfig(cfg), requests: make(chan vectorPublication)}
}

func (b *VectorBroadcast) Publish(ctx context.Context, e vectoroutbox.Event) error {
	if b.cfg.URL == "" {
		return errors.New("vector broadcast disconnected")
	}
	req := vectorPublication{ctx: ctx, event: e, done: make(chan error, 1)}
	select {
	case b.requests <- req:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *VectorBroadcast) publish(ctx context.Context, ch *amqp.Channel, e vectoroutbox.Event) error {
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	confirmation, err := ch.PublishWithDeferredConfirmWithContext(ctx, b.cfg.VideoExchange, invalidationRouting, false, false, amqp.Publishing{
		ContentType: "application/json", Body: body, MessageId: strconv.FormatUint(e.ID, 10),
	})
	if err != nil {
		return err
	}
	if confirmation == nil {
		return errors.New("vector broadcast confirms disabled")
	}
	ok, err := confirmation.WaitContext(ctx)
	if err == nil && !ok {
		return errors.New("vector broadcast negatively acknowledged")
	}
	return err
}

func (b *VectorBroadcast) Run(ctx context.Context, ready func(bool), invalidate func(string, int64)) {
	for ctx.Err() == nil {
		if err := b.connect(ctx, ready, invalidate); err != nil && ctx.Err() == nil {
			zap.L().Warn("vector broadcast disconnected", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (b *VectorBroadcast) connect(ctx context.Context, ready func(bool), invalidate func(string, int64)) error {
	conn, err := amqp.DialConfig(b.cfg.URL, amqp.Config{Dial: amqp.DefaultDial(2 * time.Second), Heartbeat: 5 * time.Second})
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseDeadline(time.Now().Add(time.Second)) }()
	pub, err := conn.Channel()
	if err != nil {
		return err
	}
	if err = pub.ExchangeDeclare(b.cfg.VideoExchange, "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if err = pub.Confirm(false); err != nil {
		return err
	}
	closed := pub.NotifyClose(make(chan *amqp.Error, 1))
	var deliveries <-chan amqp.Delivery
	if invalidate != nil {
		ch, err := conn.Channel()
		if err != nil {
			return err
		}
		queue, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			return err
		}
		if err := ch.QueueBind(queue.Name, invalidationRouting, b.cfg.VideoExchange, false, nil); err != nil {
			return err
		}
		deliveries, err = ch.ConsumeWithContext(ctx, queue.Name, "", false, true, false, false, nil)
		if err != nil {
			return err
		}
		ready(true)
		defer ready(false)
	}
	// The AMQP write itself cannot be interrupted by the caller's context.
	// Serialize sends on a dedicated channel; timed-out callers leave their row
	// in the outbox and never block the subscription or a business request.
	sender, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		for {
			select {
			case <-sender.Done():
				return
			case req := <-b.requests:
				req.done <- b.publish(req.ctx, pub, req.event)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-closed:
			return errors.New("vector publisher closed")
		case msg, ok := <-deliveries:
			if !ok {
				return errors.New("vector subscription closed")
			}
			var e vectoroutbox.Event
			if err := json.Unmarshal(msg.Body, &e); err != nil || e.VideoID <= 0 || e.Model == "" {
				if err := msg.Reject(false); err != nil {
					return err
				}
				continue
			}
			if e.Format == vectoroutbox.Format {
				invalidate(e.Model, e.VideoID)
			}
			if err := msg.Ack(false); err != nil {
				return fmt.Errorf("ack invalidation: %w", err)
			}
		}
	}
}
