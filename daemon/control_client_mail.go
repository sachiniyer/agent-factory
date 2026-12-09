package daemon

// CallMail calls one mailbox route on the local daemon, starting it when
// needed. method is the route verb, for example "SendMail".
func CallMail(method string, req, resp any) error {
	if !mailMethods[method] {
		return errUnknownMailMethod(method)
	}
	return callDaemon(method, req, resp)
}

var mailMethods = map[string]bool{
	"SendMail": true, "CheckMail": true, "ListMail": true, "GetMail": true,
}
