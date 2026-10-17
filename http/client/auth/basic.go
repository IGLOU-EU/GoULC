/*
 * Copyright 2025 Adrien Kara
 *
 * This file is part of GoULC.
 *
 * This is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Lesser General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Lesser General Public License for more details.
 *
 * You should have received a copy of the GNU Lesser General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 *
 * SPDX-License-Identifier: LGPL-3.0-or-later
 */

package auth

import (
	"encoding/base64"
	"net/url"

	"gitlab.com/iglou.eu/goulc/hided"
)

const (
	// BasicName is the identifier for this authentication method
	BasicName = "auth.Basic"
	// BasicSeparator is used to separate components in basic calculation
	BasicSeparator = ":"
	// BasicHeaderName is the HTTP header name for authentication
	BasicHeaderName = "Authorization"
	// BasicValuePrefix is the prefix for the basic authentication value
	BasicValuePrefix = "Basic "
)

// Verify Basic implements Authenticator interface
var _ Authenticator = (*Basic)(nil)

// Basic struct implements the Authenticator interface.
// Mutating UserID or Password after NewBasic leaves the precomputed
// header stale, rebuild the instance with NewBasic instead.
type Basic struct {
	// UserID is the user ID
	UserID string
	// Password is the password in hidden mode
	Password hided.String

	// header caches the "Basic ..." value so the credentials are not
	// re-encoded on every request.
	header string
}

// NewBasic creates a new Basic authentication instance with
// the provided credentials. It returns an error if the
// provided credentials are empty.
func NewBasic(userID string, password hided.String) (Basic, error) {
	if userID == "" {
		return Basic{}, ErrNoUserID
	}

	if password.IsEmpty() {
		return Basic{}, ErrNoPassword
	}

	return Basic{
		UserID:   userID,
		Password: password,
		header:   BasicValuePrefix + BasicUserPass(userID, password.Reveal()),
	}, nil
}

// Name returns the identifier for this authentication method.
func (_ *Basic) Name() string {
	return BasicName
}

// Update implements the Authenticator interface.
// This method is a no-op as there is no state to update.
func (_ *Basic) Update() error {
	return nil
}

// Header returns the header name and the header line with prefix and
// base64 value.
// Basic auth does not require method, url or body to build the header.
// RFC 2617 §2: https://www.rfc-editor.org/rfc/rfc2617#section-2
func (b *Basic) Header(_ string, _ *url.URL, _ []byte,
) (headerKey, headerValue string, err error) {
	// Instances built without NewBasic have no precomputed header,
	// encode the credentials on the fly for them.
	if b.header == "" {
		return BasicHeaderName, BasicValuePrefix +
			BasicUserPass(b.UserID, b.Password.Reveal()), nil
	}

	return BasicHeaderName, b.header, nil
}

// Clone creates a deep copy of the instance.
// This ensures that modifications don't affect the original instance.
func (b *Basic) Clone() Authenticator {
	return &Basic{
		UserID:   b.UserID,
		Password: b.Password,
		header:   b.header,
	}
}

// BasicUserPass returns the base64 value of userid and password separated
// by a single colon ":", as defined in the Basic auth RFC.
// RFC 2617 §2: https://www.rfc-editor.org/rfc/rfc2617#section-2
func BasicUserPass(userid, password string) string {
	return base64.StdEncoding.EncodeToString(
		[]byte(userid + BasicSeparator + password))
}
