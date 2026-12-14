package aipapi

func checkRefusalMessage(message Message, itemIndex int) error {
	var form ChatRefusalContent
	var top, content, text, other int
	for _, part := range message.Parts {
		switch part.Kind {
		case PartRefusal:
			if part.ChatRefusalContent == "" {
				content++
			} else {
				top++
				form = part.ChatRefusalContent
			}
		case PartText:
			text++
		case PartReasoning:
		case PartJSON:
			if part.ToolCallID == "" || part.ToolName == "" {
				other++
			}
		default:
			other++
		}
	}
	if top+content == 0 {
		return nil
	}
	fail := func() error {
		return projectionErr(ProjectionReasonRefusal, itemField(itemIndex).String(), "assistant refusal content form cannot be preserved")
	}
	if message.Role != RoleAssistant || top > 1 || content > 1 || other > 0 || content > 0 && text > 0 {
		return fail()
	}
	switch form {
	case "":
	case ChatRefusalContentOmitted, ChatRefusalContentNull:
		if text+content != 0 {
			return fail()
		}
	case ChatRefusalContentText:
		if text > 1 || content != 0 {
			return fail()
		}
	case ChatRefusalContentArray:
		if text+content == 0 {
			return fail()
		}
	default:
		return fail()
	}
	return nil
}
