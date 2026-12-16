package apiclient

import "github.com/sachiniyer/agent-factory/daemon"

// The `af ask` routes (#8448) as typed calls, for the TUI's answer overlay.
// The CLI drives the same routes through CallMail; these send exactly the
// request they are given, so the caller decides the identity — no session id
// is the sessionless operator, the one caller that answers a question to
// human.

// ListQuestions lists the questions the caller asked or must answer, over
// /v1/ListQuestions.
func (c *Client) ListQuestions(req daemon.ListQuestionsRequest) (daemon.ListQuestionsResponse, error) {
	var resp daemon.ListQuestionsResponse
	if err := c.call("ListQuestions", req, &resp); err != nil {
		return daemon.ListQuestionsResponse{}, err
	}
	return resp, nil
}

// GetQuestion reads one question and its answer, over /v1/GetQuestion. It
// sends no wait: a waiting read belongs on CallMailWait, whose deadline
// covers it.
func (c *Client) GetQuestion(req daemon.GetQuestionRequest) (daemon.QuestionView, error) {
	req.WaitMs = 0
	var resp daemon.QuestionView
	if err := c.call("GetQuestion", req, &resp); err != nil {
		return daemon.QuestionView{}, err
	}
	return resp, nil
}

// AnswerQuestion answers one question, over /v1/AnswerQuestion. The first
// answer stands: a second is refused (409) and the first is kept.
func (c *Client) AnswerQuestion(req daemon.AnswerQuestionRequest) (daemon.AnswerQuestionResponse, error) {
	var resp daemon.AnswerQuestionResponse
	if err := c.call("AnswerQuestion", req, &resp); err != nil {
		return daemon.AnswerQuestionResponse{}, err
	}
	return resp, nil
}
