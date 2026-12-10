package knownfields

func Chat() Catalog {
	return Catalog{
		"model":                 {Class: Forwarded},
		"stream":                {Class: Mapped},
		"messages":              {Class: Mapped},
		"tools":                 {Class: Mapped},
		"tool_choice":           {Class: Translated},
		"temperature":           {Class: Mapped},
		"top_p":                 {Class: Mapped},
		"max_tokens":            {Class: Mapped},
		"max_completion_tokens": {Class: Translated},
		"parallel_tool_calls":   {Class: Mapped},
		"reasoning_effort":      {Class: Mapped},
		"verbosity":             {Class: Mapped},
		"stream_options":        {Class: Forwarded},
		"prompt_cache_key":      {Class: Mapped},
		"logprobs":              {Class: Forwarded},
		"top_logprobs":          {Class: Forwarded},
		"metadata":              {Class: Forwarded},
		"n":                     {Class: Refused},
		"stop":                  {Class: Mapped},
		"presence_penalty":      {Class: Mapped},
		"frequency_penalty":     {Class: Mapped},
		"logit_bias":            {Class: Mapped},
		"seed":                  {Class: Mapped},
		"suffix":                {Class: Degraded},
	}
}

func Responses() Catalog {
	return Catalog{
		"model":                {Class: Forwarded},
		"stream":               {Class: Mapped},
		"background":           {Class: Refused},
		"input":                {Class: Mapped},
		"instructions":         {Class: Mapped},
		"tools":                {Class: Mapped},
		"tool_choice":          {Class: Translated},
		"parallel_tool_calls":  {Class: Mapped},
		"temperature":          {Class: Mapped},
		"top_p":                {Class: Mapped},
		"max_output_tokens":    {Class: Mapped},
		"metadata":             {Class: Forwarded},
		"prompt_cache_key":     {Class: Mapped},
		"previous_response_id": {Class: Translated},
		"store":                {Class: Forwarded},
		"truncation":           {Class: Forwarded},
		"text":                 {Class: Translated},
	}
}

func Anthropic() Catalog {
	return Catalog{
		"model":          {Class: Forwarded},
		"stream":         {Class: Mapped},
		"max_tokens":     {Class: Mapped},
		"messages":       {Class: Mapped},
		"system":         {Class: Mapped},
		"temperature":    {Class: Mapped},
		"top_p":          {Class: Mapped},
		"tools":          {Class: Mapped},
		"tool_choice":    {Class: Translated},
		"cache_control":  {Class: Mapped},
		"metadata":       {Class: Forwarded},
		"output_config":  {Class: Mapped},
		"top_k":          {Class: Mapped},
		"stop_sequences": {Class: Mapped},
		"thinking":       {Class: Mapped},
	}
}
