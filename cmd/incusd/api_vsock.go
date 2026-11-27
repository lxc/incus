package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"net/http"

	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/state"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
)

func authenticateAgentCert(s *state.State, r *http.Request) (bool, instance.Instance, error) {
	var vsockID int

	_, err := fmt.Sscanf(r.RemoteAddr, "vm(%d)", &vsockID)
	if err != nil {
		return false, nil, err
	}

	var clusterInsts []cluster.Instance

	err = s.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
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

	if len(r.TLS.PeerCertificates) == 0 {
		return false, nil, nil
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
