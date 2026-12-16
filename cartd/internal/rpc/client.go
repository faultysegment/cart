package rpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	cartv1 "github.com/faultysegment/cart/cartd/gen/proto/go/cart/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// DialUnix connects a gRPC CartServiceClient to a local cartd Unix domain socket.
func DialUnix(_ context.Context, sockPath string) (cartv1.CartServiceClient, *grpc.ClientConn, error) {
	conn, err := grpc.NewClient(
		"unix://"+sockPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("dial unix %q: %w", sockPath, err)
	}
	return cartv1.NewCartServiceClient(conn), conn, nil
}

// DialTLS connects a gRPC CartServiceClient to a remote cartd over TLS with static bearer token auth.
func DialTLS(_ context.Context, addr, caCertFile, bearerToken string) (cartv1.CartServiceClient, *grpc.ClientConn, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caCertFile != "" {
		pemBytes, err := os.ReadFile(caCertFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read CA cert %q: %w", caCertFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, nil, fmt.Errorf("failed to parse CA cert %q", caCertFile)
		}
		tlsCfg.RootCAs = pool
	}
	conn, err := grpc.NewClient(
		addr,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
		grpc.WithPerRPCCredentials(bearerCredentials{token: bearerToken}),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("dial tls %q: %w", addr, err)
	}
	return cartv1.NewCartServiceClient(conn), conn, nil
}
