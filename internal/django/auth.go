package django

// SchemeStaffBearer is the Authorization scheme of a platform staff token
// (Django's tenant.api_tokens): the page editor's builder session. Django
// keeps it apart from Bearer, whose tokens it looks up elsewhere.
const SchemeStaffBearer = "StaffBearer"

const schemeBearer = "Bearer"

// Auth is the credential a call carries in Authorization: its scheme and
// its token. Django tells a staff credential's kind by the scheme alone:
// Bearer for an OAuth token (an AI app's, through /mcp/admin), StaffBearer
// for a builder session (the page editor's assistant). A call that takes
// an Auth is served for either; Django refuses one its route does not
// accept.
type Auth struct {
	scheme string
	token  string
}

// Bearer is an OAuth access token.
func Bearer(token string) Auth {
	return Auth{scheme: schemeBearer, token: token}
}

// StaffBearer is a platform staff token: an editor's builder session.
func StaffBearer(token string) Auth {
	return Auth{scheme: SchemeStaffBearer, token: token}
}

func (a Auth) headers() map[string]string {
	return map[string]string{"Authorization": a.scheme + " " + a.token}
}

func bearerHeaders(token string) map[string]string {
	return Bearer(token).headers()
}
