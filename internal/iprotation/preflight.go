package iprotation

// PreflightIssue is a reason a rotation cannot be submitted now. It is checked
// from stored state only; a preflight never contacts the provider.
type PreflightIssue string

const (
	PreflightConfigMissing         PreflightIssue = "config_missing"
	PreflightConfigDisabled        PreflightIssue = "config_disabled"
	PreflightConfigIncomplete      PreflightIssue = "config_incomplete"
	PreflightServerDisabled        PreflightIssue = "server_disabled"
	PreflightCurrentIPUnset        PreflightIssue = "current_ip_unset"
	PreflightCurrentIPUnverified   PreflightIssue = "current_ip_unverified"
	PreflightOperationInFlight     PreflightIssue = "operation_in_flight"
	PreflightCredentialUnavailable PreflightIssue = "credential_unavailable"
)

// PreflightIssues lists every issue in the order preflight reports them.
var PreflightIssues = []PreflightIssue{
	PreflightConfigMissing,
	PreflightConfigDisabled,
	PreflightConfigIncomplete,
	PreflightServerDisabled,
	PreflightCurrentIPUnset,
	PreflightCurrentIPUnverified,
	PreflightOperationInFlight,
	PreflightCredentialUnavailable,
}

// Valid reports whether i is a known issue.
func (i PreflightIssue) Valid() bool {
	for _, v := range PreflightIssues {
		if v == i {
			return true
		}
	}
	return false
}
