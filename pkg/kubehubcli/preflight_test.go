package kubehubcli

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCIDRConflictOptionsIncludesRebootAsThirdOption(t *testing.T) {
	options := cidrConflictOptions(true, "172.19.0.0/16", "172.20.0.0/16")

	require.Len(t, options, 3)
	require.Contains(t, options[0], "Update cluster to PodCIDR=172.19.0.0/16, ServiceCIDR=172.20.0.0/16")
	require.Contains(t, options[1], "Skip")
	require.Contains(t, options[2], "Reboot now and retry after reboot")
	require.Contains(t, options[2], "will reboot now")
	require.Contains(t, options[2], "Ctrl-C")
}

func TestCIDRConflictOptionsWithoutUpdateStillOffersReboot(t *testing.T) {
	options := cidrConflictOptions(false, "", "")

	require.Len(t, options, 2)
	require.Contains(t, options[1], "Reboot now and retry after reboot")
}

func TestRequestRebootForResetLeftoverAbortsJoin(t *testing.T) {
	originalRebootSystem := rebootSystem
	rebootCalled := false
	rebootSystem = func() error {
		rebootCalled = true
		return nil
	}
	defer func() { rebootSystem = originalRebootSystem }()

	result := &PreflightResult{}
	err := requestRebootForResetLeftover(result)

	require.True(t, rebootCalled)
	require.True(t, result.RebootRequested)
	require.ErrorIs(t, err, ErrRebootRequested)
}

func TestRequestRebootForResetLeftoverReportsRebootFailure(t *testing.T) {
	originalRebootSystem := rebootSystem
	rebootSystem = func() error {
		return errors.New("systemctl reboot failed")
	}
	defer func() { rebootSystem = originalRebootSystem }()

	result := &PreflightResult{}
	err := requestRebootForResetLeftover(result)

	require.True(t, result.RebootRequested)
	require.ErrorIs(t, err, ErrRebootRequested)
	require.Contains(t, err.Error(), "systemctl reboot failed")
}
