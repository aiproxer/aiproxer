package aipruntime

import "github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"

// Host admission is an optional, neutral HTTP host attachment.
type (
	HostAdmissionFactory = hostadmission.Factory
	HostAdmissionInput   = hostadmission.Input
	HostAdmissionHooks   = hostadmission.Hooks
)
