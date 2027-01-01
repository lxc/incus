package ovn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	ovsdbCache "github.com/ovn-kubernetes/libovsdb/cache"
	ovsdbClient "github.com/ovn-kubernetes/libovsdb/client"
	ovsdbModel "github.com/ovn-kubernetes/libovsdb/model"

	ovnSB "github.com/lxc/incus/v7/internal/server/network/ovn/schema/ovn-sb"
)

// SB client.
type SB struct {
	client *timeoutClient
	cookie ovsdbClient.MonitorCookie
}

// NewSB initializes new OVN client for Southbound operations.
func NewSB(dbAddr string, sslCACert string, sslClientCert string, sslClientKey string) (*SB, error) {
	// Prepare the OVSDB client.
	dbSchema, err := ovnSB.FullDatabaseModel()
	if err != nil {
		return nil, err
	}

	discard := logr.Discard()

	reconnect := newReconnectBackOff()
	options := []ovsdbClient.Option{ovsdbClient.WithLogger(&discard), ovsdbClient.WithInactivityCheck(20*time.Second, 5*time.Second, reconnect)}
	for entry := range strings.SplitSeq(dbAddr, ",") {
		options = append(options, ovsdbClient.WithEndpoint(entry))
	}

	// Handle SSL.
	if strings.Contains(dbAddr, "ssl:") {
		// Validation.
		if sslClientCert == "" {
			return nil, errors.New("OVN is configured to use SSL but no client certificate was found")
		}

		if sslClientKey == "" {
			return nil, errors.New("OVN is configured to use SSL but no client key was found")
		}

		// Prepare the client.
		clientCert, err := tls.X509KeyPair([]byte(sslClientCert), []byte(sslClientKey))
		if err != nil {
			return nil, err
		}

		tlsConfig := &tls.Config{
			Certificates:       []tls.Certificate{clientCert},
			InsecureSkipVerify: true,
		}

		// Add CA check if provided.
		if sslCACert != "" {
			clientCAPool := x509.NewCertPool()
			ok := clientCAPool.AppendCertsFromPEM([]byte(sslCACert))
			if !ok {
				return nil, errors.New("Invalid CA")
			}

			tlsConfig.VerifyPeerCertificate = func(rawCerts [][]byte, chains [][]*x509.Certificate) error {
				if len(rawCerts) < 1 {
					return errors.New("Missing server certificate")
				}

				// Load the chain.
				intermediates := x509.NewCertPool()
				if len(rawCerts) > 1 {
					for _, rawCert := range rawCerts[1:] {
						cert, _ := x509.ParseCertificate(rawCert)
						if cert != nil {
							intermediates.AddCert(cert)
						}
					}
				}

				// Load the main server certificate.
				cert, _ := x509.ParseCertificate(rawCerts[0])
				if cert == nil {
					return errors.New("Bad server certificate")
				}

				// Validate.
				opts := x509.VerifyOptions{
					Roots:         clientCAPool,
					Intermediates: intermediates,
				}

				_, err := cert.Verify(opts)
				return err
			}
		}

		// Add the TLS config to the client.
		options = append(options, ovsdbClient.WithTLSConfig(tlsConfig))
	}

	// Connect to OVSDB.
	ovn, err := ovsdbClient.NewOVSDBClient(dbSchema, options...)
	if err != nil {
		return nil, err
	}

	// Bound the initial connection and monitor setup.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	err = ovn.Connect(ctx)
	if err != nil {
		return nil, err
	}

	err = ovn.Echo(ctx)
	if err != nil {
		return nil, err
	}

	// Set up monitor for the tables we use.
	monitorCookie, err := ovn.Monitor(ctx, ovn.NewMonitor(
		ovsdbClient.WithTable(&ovnSB.Chassis{}),
		ovsdbClient.WithTable(&ovnSB.DatapathBinding{}),
		ovsdbClient.WithTable(&ovnSB.PortBinding{}),
		ovsdbClient.WithTable(&ovnSB.ServiceMonitor{}),
	))
	if err != nil {
		return nil, err
	}

	// Set up event handlers.
	eventHandler := &ovsdbCache.EventHandlerFuncs{}
	eventHandler.AddFunc = func(table string, newModel ovsdbModel.Model) {
		sbEventHandlersMu.Lock()
		defer sbEventHandlersMu.Unlock()

		if sbEventHandlers == nil {
			return
		}

		for _, handler := range sbEventHandlers {
			if handler.Hook != nil && slices.Contains(handler.Tables, table) {
				go handler.Hook("add", table, nil, newModel)
			}
		}
	}

	eventHandler.UpdateFunc = func(table string, oldModel ovsdbModel.Model, newModel ovsdbModel.Model) {
		sbEventHandlersMu.Lock()
		defer sbEventHandlersMu.Unlock()

		if sbEventHandlers == nil {
			return
		}

		for _, handler := range sbEventHandlers {
			if handler.Hook != nil && slices.Contains(handler.Tables, table) {
				go handler.Hook("update", table, oldModel, newModel)
			}
		}
	}

	eventHandler.DeleteFunc = func(table string, oldModel ovsdbModel.Model) {
		sbEventHandlersMu.Lock()
		defer sbEventHandlersMu.Unlock()

		if sbEventHandlers == nil {
			return
		}

		for _, handler := range sbEventHandlers {
			if handler.Hook != nil && slices.Contains(handler.Tables, table) {
				go handler.Hook("remove", table, oldModel, nil)
			}
		}
	}

	ovn.Cache().AddEventHandler(eventHandler)

	// Create the SB struct.
	client := &SB{
		client: &timeoutClient{Client: ovn, reconnect: reconnect, name: "southbound"},
		cookie: monitorCookie,
	}

	// Set finalizer to close the client.
	runtime.SetFinalizer(client, func(o *SB) {
		o.Close()
	})

	return client, nil
}

// Close stops the monitor and disconnects from the database.
func (o *SB) Close() {
	o.client.close(o.cookie)
}
