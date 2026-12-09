package execbackend

// GenerationControlSupport describes the requested controls for one candidate.
// ThinkingEffort is a documented qualitative substitute when Thinking is false.
type GenerationControlSupport struct {
	StopSequences          bool
	TopK                   bool
	Thinking               bool
	ThinkingEffort         string
	ThinkingEffortExact    bool
	Seed                   bool
	PresencePenalty        bool
	FrequencyPenalty       bool
	LogitBias              bool
	MessageNames           bool
	ChatLogprobs           bool
	AnthropicOutputFormat  bool
	ChatToolStrictnessLoss bool
	// Rejection preserves a backend-specific refusal before generic projection.
	Rejection error
}
