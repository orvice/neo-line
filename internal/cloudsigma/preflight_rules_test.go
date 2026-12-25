package cloudsigma

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// TestRecoverabilitySummaryMatchesTheStorageEvidence proves the operator-facing
// sentence tracks the actual evidence rather than a generic fallback.
func TestRecoverabilitySummaryMatchesTheStorageEvidence(t *testing.T) {
	cases := map[string]struct {
		mutate func(*cloudsigmatest.Fixture)
		want   string
	}{
		"candidate": {
			mutate: func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true },
			want:   "已确认无临时盘依赖，实例数据可在停机后保留。",
		},
		"ephemeral detected": {
			mutate: nil,
			want:   "检测到临时盘（local 存储），停机将丢失数据，不可恢复。",
		},
		"ephemeral unknown": {
			mutate: func(f *cloudsigmatest.Fixture) { f.OmitEphemeralFlag = true },
			want:   "检测到临时盘（local 存储），停机将丢失数据，不可恢复。",
		},
		"storage fine but other check failed": {
			// Static mode with no ephemeral drive: storage is recoverable but the
			// mode blocks.
			mutate: func(f *cloudsigmatest.Fixture) {
				f.BoundIPv4Conf = "static"
				f.BoundIPSubscriptionID = "8110"
				f.SystemDriveOnly = true
			},
			want: "已确认无临时盘依赖，但其他预检项未通过，仍不可变更。",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, tc.mutate)
			report := env.evaluator.Evaluate(context.Background())
			if report.RecoverabilitySummary != tc.want {
				t.Fatalf("RecoverabilitySummary = %q, want %q", report.RecoverabilitySummary, tc.want)
			}
			if report.Disclaimer == "" {
				t.Fatal("every report must carry a disclaimer")
			}
		})
	}
}

// TestEphemeralUnknownSummary covers the branch where the property could not be
// excluded without a confirmed ephemeral drive.
func TestEphemeralUnknownSummary(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", 405)

	report := env.evaluator.Evaluate(context.Background())
	if report.EphemeralDriveDetected {
		t.Fatal("no drive was confirmed ephemeral")
	}
	if report.EphemeralDependencyExcluded {
		t.Fatal("the property could not be excluded")
	}
	if report.Recoverable {
		t.Fatal("Recoverable must be false when the property is unknown")
	}
	if !strings.Contains(report.RecoverabilitySummary, "无法排除临时盘依赖") {
		t.Fatalf("RecoverabilitySummary = %q, want the unconfirmed wording", report.RecoverabilitySummary)
	}
}

// TestLocalStorageTypeDetection covers every medium the evaluator treats as
// host-local, plus the persistent mediums it must not.
func TestLocalStorageTypeDetection(t *testing.T) {
	local := []string{"local", "local_nvme", "nvme", "local_ssd", "LOCAL_NVME", " local_nvme "}
	for _, medium := range local {
		if !isLocalStorageType(medium) {
			t.Fatalf("isLocalStorageType(%q) = false, want true", medium)
		}
	}
	persistent := []string{"", "dssd", "hdd", "ssd", "network"}
	for _, medium := range persistent {
		if isLocalStorageType(medium) {
			t.Fatalf("isLocalStorageType(%q) = true, want false", medium)
		}
	}
}

// TestLocalStorageMediumWithoutFlagBlocks proves a local medium is treated as
// ephemeral even when the region omits the is_ephemeral flag, because the data
// physically lives on the compute host.
func TestLocalStorageMediumWithoutFlagBlocks(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.DriveStorageType = "local_nvme"
		f.OmitEphemeralFlag = true
	})
	report := env.evaluator.Evaluate(context.Background())

	if !report.EphemeralDriveDetected {
		t.Fatal("a local_nvme system drive must be treated as ephemeral")
	}
	assertBlocked(t, report, ReasonEphemeralDrive)
}

// TestDriveReadFailureClassification covers the operational failure paths inside
// the drive loop, which must block rather than assume the drive is persistent.
func TestDriveReadFailureClassification(t *testing.T) {
	cases := map[string]struct {
		status int
		code   ReasonCode
	}{
		"server error":  {status: 500, code: ReasonUpstreamFailure},
		"rate limited":  {status: 429, code: ReasonUpstreamFailure},
		"unsupported":   {status: 405, code: ReasonEphemeralUnknown},
		"not found":     {status: 404, code: ReasonEphemeralUnknown},
		"not permitted": {status: 403, code: ReasonUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
			env.mock.HandleStatus("drives/"+env.fixture.SystemDriveUUID+"/", tc.status)
			report := env.evaluator.Evaluate(context.Background())

			assertBlocked(t, report, tc.code)
			if report.EphemeralDependencyExcluded {
				t.Fatal("the property must not be marked excluded after a failed read")
			}
			if report.Recoverable {
				t.Fatal("Recoverable must be false after a failed drive read")
			}
		})
	}
}

// TestSubscriptionReadFailureClassification covers the operational failure paths
// inside the subscription loop.
func TestSubscriptionReadFailureClassification(t *testing.T) {
	cases := map[string]struct {
		status int
		code   ReasonCode
	}{
		"server error": {status: 500, code: ReasonUpstreamFailure},
		"unsupported":  {status: 501, code: ReasonSubscriptionUnconfirmed},
		"not found":    {status: 404, code: ReasonSubscriptionUnconfirmed},
		"unauthorized": {status: 401, code: ReasonUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
				f.BoundIPSubscriptionID = "8110"
				f.SystemDriveOnly = true
			})
			env.mock.HandleStatus("subscriptions/8110/", tc.status)
			report := env.evaluator.Evaluate(context.Background())

			assertBlocked(t, report, tc.code)
			if report.SubscriptionStatus != "unknown" {
				t.Fatalf("SubscriptionStatus = %q, want unknown after a failed read", report.SubscriptionStatus)
			}
		})
	}
}

// TestClassifyReadFailureIsExhaustive walks every sentinel the client can return
// and asserts the evaluator maps it to a blocking code, so no failure can slip
// through as a permissive default.
func TestClassifyReadFailureIsExhaustive(t *testing.T) {
	cases := map[error]ReasonCode{
		ErrUnauthorized:        ReasonUnauthorized,
		ErrMalformedResponse:   ReasonMalformedResponse,
		ErrTimeout:             ReasonUpstreamFailure,
		ErrNetwork:             ReasonUpstreamFailure,
		ErrUpstreamError:       ReasonUpstreamFailure,
		ErrResponseTooLarge:    ReasonUpstreamFailure,
		ErrUnsupportedEndpoint: ReasonIncomplete,
		ErrUnconfirmed:         ReasonIncomplete,
		ErrResourceNotOwned:    ReasonIdentityMismatch,
		ErrInvalidConfig:       ReasonIncomplete,
		ErrPolicyViolation:     ReasonIncomplete,
		ErrNotFound:            ReasonUpstreamFailure,
	}
	for sentinel, want := range cases {
		acc := &evaluate{report: Report{}}
		classifyReadFailure(acc, sentinel)
		if len(acc.report.BlockingReasons) == 0 {
			t.Fatalf("%v produced no blocking reason", sentinel)
		}
		if !acc.report.HasBlockingReason(want) {
			t.Fatalf("%v mapped to %v, want %q", sentinel, acc.report.BlockingReasons, want)
		}
	}

	// A wrapped error must still classify through errors.Is.
	acc := &evaluate{report: Report{}}
	classifyReadFailure(acc, errors.Join(errors.New("context"), ErrUnauthorized))
	if !acc.report.HasBlockingReason(ReasonUnauthorized) {
		t.Fatalf("a wrapped error did not classify: %v", acc.report.BlockingReasons)
	}
	if !acc.unauthorized {
		t.Fatal("an unauthorized error must set the unauthorized flag")
	}
}

// TestEvaluatorClientAccessorExposesTheBoundClient covers the reuse seam Stage 3
// relies on.
func TestEvaluatorClientAccessorExposesTheBoundClient(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	if env.evaluator.Client() != env.client {
		t.Fatal("Client() did not return the client the evaluator was built with")
	}
}

// TestFinishNeverAllowsWithoutACandidate is the defensive-rule test: if a check
// path ever reaches finish without recording a blocker but also without a full
// candidate, the result must still be blocked.
func TestFinishNeverAllowsWithoutACandidate(t *testing.T) {
	// No blockers, but identity was never verified and the mode is not dhcp.
	acc := &evaluate{report: Report{Mode: ModeUnknown}}
	report := finish(acc)
	if report.ChangeAllowed {
		t.Fatal("finish allowed a change without a candidate shape")
	}
	if report.Verdict != VerdictIncomplete {
		t.Fatalf("Verdict = %q, want incomplete", report.Verdict)
	}
	if !report.HasBlockingReason(ReasonIncomplete) {
		t.Fatalf("blocking reasons = %v, want incomplete", report.BlockingReasons)
	}

	// A dhcp mode with identity verified but the ephemeral property unknown must
	// also fail closed.
	acc = &evaluate{report: Report{Mode: ModeDHCP, IdentityVerified: true}}
	report = finish(acc)
	if report.ChangeAllowed {
		t.Fatal("finish allowed a change with an unexcluded ephemeral dependency")
	}

	// The full candidate shape is the only one that passes.
	acc = &evaluate{report: Report{
		Mode:                        ModeDHCP,
		IdentityVerified:            true,
		EphemeralDependencyExcluded: true,
	}}
	report = finish(acc)
	if !report.ChangeAllowed {
		t.Fatalf("finish blocked a complete candidate: %v", report.BlockingReasons)
	}
	if !report.CandidateNotAuthorization {
		t.Fatal("a candidate must set CandidateNotAuthorization")
	}
}

// TestFinishOrdersBlockingReasonsFirst keeps the reason list readable: a consumer
// that reads only the head still sees the blocker.
func TestFinishOrdersBlockingReasonsFirst(t *testing.T) {
	acc := &evaluate{report: Report{Mode: ModeStatic}}
	acc.note(ReasonIdentityVerified)
	acc.block(ReasonStaticAssignment)
	acc.note(ReasonSubscriptionAbsent)
	report := finish(acc)

	if len(report.Reasons) == 0 {
		t.Fatal("expected reasons")
	}
	if report.Reasons[0] != ReasonStaticAssignment {
		t.Fatalf("Reasons = %v, want the blocking code first", report.Reasons)
	}
}

// TestFinishDeduplicatesReasons keeps a repeated block from inflating the list.
func TestFinishDeduplicatesReasons(t *testing.T) {
	acc := &evaluate{report: Report{Mode: ModeStatic}}
	acc.block(ReasonStaticAssignment)
	acc.block(ReasonStaticAssignment)
	report := finish(acc)

	seen := 0
	for _, code := range report.BlockingReasons {
		if code == ReasonStaticAssignment {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("ReasonStaticAssignment appears %d times, want 1: %v", seen, report.BlockingReasons)
	}
}

// TestReportHasReasonHelpers covers the query helpers Stage 3 handlers use.
func TestReportHasReasonHelpers(t *testing.T) {
	report := Report{
		Reasons:         []ReasonCode{ReasonStaticAssignment, ReasonIdentityVerified},
		BlockingReasons: []ReasonCode{ReasonStaticAssignment},
	}
	if !report.HasReason(ReasonIdentityVerified) {
		t.Fatal("HasReason missed an informational code")
	}
	if report.HasBlockingReason(ReasonIdentityVerified) {
		t.Fatal("HasBlockingReason matched an informational code")
	}
	if !report.HasBlockingReason(ReasonStaticAssignment) {
		t.Fatal("HasBlockingReason missed a blocking code")
	}
	if report.HasReason(ReasonUnbound) {
		t.Fatal("HasReason matched an absent code")
	}
}

// TestCandidateCarriesTheNotAuthorizationCode makes the D4 semantic explicit at
// the reason-code level, not only in the prose disclaimer.
func TestCandidateCarriesTheNotAuthorizationCode(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	report := env.evaluator.Evaluate(context.Background())

	if !report.HasReason(ReasonCandidateNotAuthorization) {
		t.Fatalf("reasons = %v, want candidate_not_authorization", report.Reasons)
	}
	if report.Reasons[0] != ReasonCandidate {
		t.Fatalf("Reasons[0] = %q, want the candidate code first", report.Reasons[0])
	}
	// The code must never appear on a blocked report.
	blocked := newScenarioEnv(t, nil).evaluator.Evaluate(context.Background())
	if blocked.HasReason(ReasonCandidateNotAuthorization) {
		t.Fatal("a blocked report must not claim to be a non-authorization candidate")
	}
}

// TestLocalMediumOverridesAContradictoryFlag is the regression test for the
// fail-closed precedence fix: a definition that claims a local drive is not
// ephemeral contradicts itself, and the medium must win so the instance is not
// treated as safe to stop.
func TestLocalMediumOverridesAContradictoryFlag(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) {
		f.SystemDriveOnly = true
		f.DriveStorageType = "local_nvme"
		// The fixture reports is_ephemeral: false for the system drive, which is
		// exactly the contradictory shape.
	})
	report := env.evaluator.Evaluate(context.Background())

	if !report.EphemeralDriveDetected {
		t.Fatal("a local_nvme drive must be treated as ephemeral even when the flag says otherwise")
	}
	assertBlocked(t, report, ReasonEphemeralDrive)
	if report.Recoverable {
		t.Fatal("Recoverable must be false: local storage is lost on stop")
	}
	var system *DriveReport
	for i := range report.Drives {
		if report.Drives[i].UUID == env.fixture.SystemDriveUUID {
			system = &report.Drives[i]
		}
	}
	if system == nil || system.Status != DriveEphemeral {
		t.Fatalf("system drive report = %+v, want ephemeral", system)
	}
	if system.StorageType != "local_nvme" {
		t.Fatalf("StorageType = %q, want local_nvme", system.StorageType)
	}
}

// TestPersistentMediumWithExplicitFlagIsConfirmed covers the only drive shape that
// counts as a confirmed persistent drive.
func TestPersistentMediumWithExplicitFlagIsConfirmed(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	report := env.evaluator.Evaluate(context.Background())

	if report.EphemeralDriveDetected {
		t.Fatal("a dssd drive with is_ephemeral false must not be reported as ephemeral")
	}
	if !report.EphemeralDependencyExcluded {
		t.Fatal("the absence of an ephemeral drive should be established")
	}
	if len(report.Drives) != 1 {
		t.Fatalf("Drives = %+v, want one entry", report.Drives)
	}
	drive := report.Drives[0]
	if drive.Status != DrivePersistent || !drive.Confirmed {
		t.Fatalf("drive = %+v, want confirmed persistent", drive)
	}
	if drive.StorageType != "dssd" {
		t.Fatalf("StorageType = %q, want dssd", drive.StorageType)
	}
}

// TestInstanceWithNoAttachedDriveIsRecoverable covers the positively established
// "no drive at all" shape.
func TestInstanceWithNoAttachedDriveIsRecoverable(t *testing.T) {
	env := newScenarioEnv(t, func(f *cloudsigmatest.Fixture) { f.SystemDriveOnly = true })
	// Serve a server detail with an empty attachment list.
	detail := env.fixture.ServerDetail()
	detail["drives"] = []any{}
	env.mock.HandleJSON("servers/"+env.fixture.ServerUUID+"/", detail)

	report := env.evaluator.Evaluate(context.Background())
	if !report.EphemeralDependencyExcluded {
		t.Fatal("no attached drive is a positively established absence")
	}
	if !report.Recoverable {
		t.Fatal("Recoverable should be true with no attached drive")
	}
	if len(report.Drives) != 0 {
		t.Fatalf("Drives = %+v, want none", report.Drives)
	}
	if !report.ChangeAllowed {
		t.Fatalf("the instance should be a candidate: %v", report.BlockingReasons)
	}
}
