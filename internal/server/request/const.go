package request

// CtxKey is the type used for all fields stored in the request context.
type CtxKey string

// Context keys.
const (
	// CtxAccess is the access field in request context.
	CtxAccess CtxKey = "access"

	// CtxConn is the connection field in the request context.
	CtxConn CtxKey = "conn"

	// CtxAddress is the address field in request context.
	CtxAddress CtxKey = "address"

	// CtxUsername is the username field in request context.
	CtxUsername CtxKey = "username"

	// CtxProtocol is the protocol field in request context.
	CtxProtocol CtxKey = "protocol"

	// CtxClaims is the validated OIDC claims field in request context.
	CtxClaims CtxKey = "claims"

	// CtxUnixIsRoot reports whether the request was made by the root user over the local unix socket.
	CtxUnixIsRoot CtxKey = "unix_is_root"

	// CtxForwardedAddress is the forwarded address field in request context.
	CtxForwardedAddress CtxKey = "forwarded_address"

	// CtxForwardedUsername is the forwarded username field in request context.
	CtxForwardedUsername CtxKey = "forwarded_username"

	// CtxForwardedProtocol is the forwarded protocol field in request context.
	CtxForwardedProtocol CtxKey = "forwarded_protocol"

	// CtxForwardedClaims is the forwarded OIDC claims field in request context.
	CtxForwardedClaims CtxKey = "forwarded_claims"

	// CtxForwardedUnixIsRoot reports whether the forwarded request was made by the root user over the local unix socket.
	CtxForwardedUnixIsRoot CtxKey = "forwarded_unix_is_root"

	// CtxQuery is the parsed query string field in request context.
	CtxQuery CtxKey = "query"
)

// Headers.
const (
	// HeaderForwardedAddress is the forwarded address field in request header.
	HeaderForwardedAddress = "X-Incus-forwarded-address"

	// HeaderForwardedUsername is the forwarded username field in request header.
	HeaderForwardedUsername = "X-Incus-forwarded-username"

	// HeaderForwardedProtocol is the forwarded protocol field in request header.
	HeaderForwardedProtocol = "X-Incus-forwarded-protocol"

	// HeaderForwardedClaims is the forwarded OIDC claims field (JSON) in request header.
	HeaderForwardedClaims = "X-Incus-forwarded-claims"

	// HeaderForwardedUnixIsRoot is the forwarded unix root user field in request header.
	HeaderForwardedUnixIsRoot = "X-Incus-forwarded-unix-root"
)

// ForwardedHeaders lists the headers carrying the requestor details between cluster members.
var ForwardedHeaders = []string{HeaderForwardedAddress, HeaderForwardedUsername, HeaderForwardedProtocol, HeaderForwardedClaims, HeaderForwardedUnixIsRoot}
