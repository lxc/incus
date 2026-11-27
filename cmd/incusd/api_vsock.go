package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/lxc/incus/v6/internal/server/db"
	"github.com/lxc/incus/v6/internal/server/db/cluster"
	"github.com/lxc/incus/v6/internal/server/instance"
	"github.com/lxc/incus/v6/internal/server/state"
	localUtil "github.com/lxc/incus/v6/internal/server/util"
)

// agentAuthMax is the number of requests a VM can have going through authentication at once.
const agentAuthMax = 64

var (
	agentAuths   = map[int]int{}
	agentAuthsMu sync.Mutex
)

// agentAuthStart registers an authentication attempt and returns a function to call once it's over.
func agentAuthStart(vsockID int) (func(), error) {
	agentAuthsMu.Lock()
	defer agentAuthsMu.Unlock()

	if agentAuths[vsockID] >= agentAuthMax {
		return nil, errors.New("Too many concurrent requests")
	}

	agentAuths[vsockID]++

	return func() {
		agentAuthsMu.Lock()
		defer agentAuthsMu.Unlock()

		agentAuths[vsockID]--
		if agentAuths[vsockID] <= 0 {
			delete(agentAuths, vsockID)
		}
	}, nil
}

func authenticateAgentCert(s *state.State, r *http.Request) (bool, instance.Instance, error) {
	var vsockID int

	_, err := fmt.Sscanf(r.RemoteAddr, "vm(%d)", &vsockID)
	if err != nil {
		return false, nil, err
	}

	// Don't look anything up without a client certificate.
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return false, nil, nil
	}

	// Bound the database load of a guest that isn't trusted yet.
	authDone, err := agentAuthStart(vsockID)
	if err != nil {
		return false, nil, err
	}

	defer authDone()

	var clusterInsts []cluster.Instance

	err = s.DB.Cluster.Transaction(r.Context(), func(ctx context.Context, tx *db.ClusterTx) error {
		var err error

		clusterInsts, err = tx.GetLocalInstancesWithVsockID(ctx, vsockID)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return false, nil, err
	}

	for _, clusterInst := range clusterInsts {
		inst, err := instance.LoadByProjectAndName(s, clusterInst.Project, clusterInst.Name)
		if err != nil {
			return false, nil, err
		}

		// Only a running instance can hold the vsock ID, other records are left from a previous start.
		if inst.InitPID() <= 0 {
			continue
		}

		agentCert := inst.(instance.VM).AgentCertificate()
		if agentCert == nil {
			continue
		}

		trusted, _ := localUtil.CheckTrustState(*r.TLS.PeerCertificates[0], map[string]x509.Certificate{"0": *agentCert}, nil, false)
		if trusted {
			return true, inst, nil
		}
	}

	return false, nil, nil
}
