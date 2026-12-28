package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-kit/kit/log"
	"github.com/microservices-demo/payment"
	stdopentracing "github.com/opentracing/opentracing-go"
	zipkin "github.com/openzipkin/zipkin-go-opentracing"
	"golang.org/x/net/context"
)

const (
	ServiceName = "payment"
)

func main() {
	var (
		port          = flag.String("port", "8080", "Port to bind HTTP listener")
		zip           = flag.String("zipkin", os.Getenv("ZIPKIN"), "Zipkin address")
		declineAmount = flag.Float64("decline", 105, "Decline payments over certain amount")
	)
	flag.Parse()
	var tracer stdopentracing.Tracer
	{
		// Log domain.
		var logger log.Logger
		{
			logger = log.NewLogfmtLogger(os.Stderr)
			logger = log.NewContext(logger).With("ts", log.DefaultTimestampUTC)
			logger = log.NewContext(logger).With("caller", log.DefaultCaller)
		}
		// Find service local IP.
		conn, err := net.Dial("udp", "8.8.8.8:80")
		if err != nil {
			logger.Log("err", err)
			os.Exit(1)
		}
		localAddr := conn.LocalAddr().(*net.UDPAddr)
		host := strings.Split(localAddr.String(), ":")[0]
		defer conn.Close()
		if *zip == "" {
			tracer = stdopentracing.NoopTracer{}
		} else {
			logger := log.NewContext(logger).With("tracer", "Zipkin")
			logger.Log("addr", zip)
			collector, err := zipkin.NewHTTPCollector(
				*zip,
				zipkin.HTTPLogger(logger),
			)
			if err != nil {
				logger.Log("err", err)
				os.Exit(1)
			}
			tracer, err = zipkin.NewTracer(
				zipkin.NewRecorder(collector, false, fmt.Sprintf("%v:%v", host, port), ServiceName),
			)
			if err != nil {
				logger.Log("err", err)
				os.Exit(1)
			}
		}
		stdopentracing.InitGlobalTracer(tracer)

	}
	// Mechanical stuff.
	errc := make(chan error)
	ctx := context.Background()

	// Charges named with a reference, and refunds, are kept in PAYMENT_DATA_FILE so that a refund is paid once even
	// across restarts. Without it records are kept in memory and refunds are switched off.
	refundToken := os.Getenv("PAYMENT_REFUND_TOKEN")
	store := payment.NewMemoryStore()
	if path := os.Getenv("PAYMENT_DATA_FILE"); path != "" {
		days := 365
		if v, err := strconv.Atoi(os.Getenv("PAYMENT_RETENTION_DAYS")); err == nil && v > 0 {
			days = v
		}
		var err error
		store, err = payment.OpenStore(path, time.Duration(days)*24*time.Hour, time.Now().UTC())
		if err != nil {
			fmt.Fprintln(os.Stderr, "payment store:", err)
			os.Exit(1)
		}
		defer store.Close()
	} else if refundToken != "" {
		fmt.Fprintln(os.Stderr, "PAYMENT_DATA_FILE is not set: refunds are switched off (they could be paid twice after a restart)")
		refundToken = ""
	}
	// Currencies accepted besides USD, with the rates orders prices them at: read from orders (CURRENCY_SOURCE_URL,
	// its GET /currencies) every minute, so they cannot drift apart. CURRENCY_RATES is used until orders answers.
	currencies, err := payment.ParseCurrencies(os.Getenv("CURRENCY_RATES"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	source := payment.NewCurrencySource(currencies)
	// Only orders may charge (PAYMENT_AUTH_TOKEN, header X-Payment-Token): every charge with a reference is recorded on
	// disk and can later be refunded. Without the token no charge is accepted.
	paymentToken := os.Getenv("PAYMENT_AUTH_TOKEN")
	if paymentToken == "" {
		fmt.Fprintln(os.Stderr, "PAYMENT_AUTH_TOKEN is not set: no charge will be accepted")
	}
	handler, logger := payment.WireUpWithOptions(ctx, float32(*declineAmount), source, store,
		payment.HandlerOptions{RefundToken: refundToken, PaymentToken: paymentToken, RequirePaymentToken: true}, tracer, ServiceName)
	if url := os.Getenv("CURRENCY_SOURCE_URL"); url != "" {
		go payment.PollCurrencies(source, url, time.Minute, func(kv ...interface{}) { logger.Log(kv...) })
	}

	// Create and launch the HTTP server.
	go func() {
		logger.Log("transport", "HTTP", "port", *port)
		errc <- http.ListenAndServe(":"+*port, handler)
	}()

	// Capture interrupts.
	go func() {
		c := make(chan os.Signal)
		signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
		errc <- fmt.Errorf("%s", <-c)
	}()

	logger.Log("exit", <-errc)
}
