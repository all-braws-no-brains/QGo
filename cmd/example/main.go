package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/all-braws-no-brains/QGo/pkg/queue"
)

type EmailJob struct {
	To      string
	Subject string
	Body    string
}

func main() {
	host := os.Getenv("SMTP_HOST")
	port := os.Getenv("SMTP_PORT")
	from := os.Getenv("SMTP_FROM")
	to := os.Getenv("SMTP_TO")
	password := os.Getenv("QGO_SMTP_PASSWORD")
	if password == "" {
		password = os.Getenv("SMTP_PASSWORD")
	}

	q := queue.NewQueue[EmailJob](100)
	dlq := queue.NewDeadLetterQueue[EmailJob]()
	pool, err := queue.NewWorkerPool(q, func(ctx context.Context, job queue.Job[EmailJob]) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if host == "" || port == "" || from == "" || password == "" {
			return errors.New("set SMTP_HOST, SMTP_PORT, SMTP_FROM and QGO_SMTP_PASSWORD (or SMTP_PASSWORD)")
		}
		address := net.JoinHostPort(host, port)
		auth := smtp.PlainAuth("", from, password, host)
		message := []byte("To: " + job.Payload.To + "\r\nSubject: " + job.Payload.Subject +
			"\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + job.Payload.Body)
		return smtp.SendMail(address, auth, from, []string{job.Payload.To}, message)
	}, queue.PoolConfig[EmailJob]{
		Workers: 4,
		Retry:   queue.DefaultRetryPolicy(),
		DLQ:     dlq,
	})
	if err != nil {
		panic(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := pool.Start(context.Background()); err != nil {
		panic(err)
	}

	if to != "" {
		if err := q.Enqueue(ctx, queue.Job[EmailJob]{
			ID:      "welcome-email",
			Payload: EmailJob{To: to, Subject: "QGo example", Body: "Hello from QGo."},
		}); err != nil {
			fmt.Fprintln(os.Stderr, "enqueue:", err)
		}
	} else {
		fmt.Println("Set SMTP_TO to enqueue the example email. Press Ctrl-C to stop.")
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Shutdown(shutdownCtx, true); err != nil {
		fmt.Fprintln(os.Stderr, "shutdown:", err)
	}
	fmt.Printf("shutdown complete; dead-lettered jobs: %d\n", dlq.Len())
}
