package repository

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	"pipelineforge/internal/queue"

	"github.com/rabbitmq/amqp091-go"
)

type Publisher struct {
	broker   *queue.RabbitMQ
	returned <-chan amqp091.Return
}

func NewPublisher(broker *queue.RabbitMQ) (*Publisher, error) {
	if err := broker.Channel.Confirm(false); err != nil {
		return nil, err
	}
	return &Publisher{broker, broker.Channel.NotifyReturn(make(chan amqp091.Return, 1))}, nil
}

func (p *Publisher) publish(ctx context.Context, msg job) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	confirm, err := p.broker.Channel.PublishWithDeferredConfirmWithContext(ctx, "",
		p.broker.Queue.Name, true, false, amqp091.Publishing{
			MessageId: msg.ID, ContentType: "application/json", DeliveryMode: amqp091.Persistent, Body: body,
		})
	if err != nil {
		return err
	}
	ok, err := confirm.WaitContext(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("RabbitMQ did not confirm publish")
	}
	select {
	case <-p.returned:
		return errors.New("RabbitMQ could not route the job")
	default:
		return nil
	}
}

func DispatchLoop(ctx context.Context, s Store, brokerURL, queueName string) {
	for ctx.Err() == nil {
		if err := dispatchConnected(ctx, s, brokerURL, queueName); err != nil && ctx.Err() == nil {
			log.Printf("repository dispatcher: %v", err)
		}
		wait(ctx, 2*time.Second)
	}
}

func dispatchConnected(ctx context.Context, s Store, brokerURL, queueName string) error {
	broker, err := queue.NewRabbitMQ(brokerURL, queueName)
	if err != nil {
		return err
	}
	defer broker.Close()
	publisher, err := NewPublisher(broker)
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		sent, err := s.Dispatch(attempt, publisher.publish)
		cancel()
		if err != nil {
			return err
		}
		if !sent {
			wait(ctx, time.Second)
		}
	}
	return ctx.Err()
}

func wait(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
