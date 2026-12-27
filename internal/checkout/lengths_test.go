package checkout

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/text"
)

// The longest submission a surface takes, in characters that JSON spells with
// the most bytes, is a session of less than 26 KB. Each length is the store's.
func TestTheLongestSubmissionHasABound(t *testing.T) {
	of := func(n int) string { return strings.Repeat("\x01", n) }
	s := NewSession("demostore", "shop.example.test", ProtocolUCP,
		"29eb4495-e018-45e7-b59c-6646302bd4ef")
	s.Buyer = Buyer{FirstName: of(150), LastName: of(150), Email: of(255),
		Phone: of(128)}
	s.Fulfillment = Fulfillment{Kind: FulfillmentHomeDelivery,
		ProviderCode: of(32), CountryCode: of(2), City: of(100),
		Zipcode: of(20), Street: of(255), AddressLine2: of(255),
		RegionID: of(16)}
	s.Locality = Locality{CountryCode: "GR", PostalCode: of(20)}
	codes := make([]string, maxDiscountCodes)
	for i := range codes {
		codes[i] = of(5000)
	}
	require.NoError(t, CheckDiscountCodes(codes))
	require.Error(t, CheckDiscountCodes(append(codes, "one more")))
	s.DiscountCodes = heldCodes(codes)
	for _, code := range s.DiscountCodes {
		assert.Len(t, code, django.MaxCouponLength()+1)
		s.RejectedDiscounts = append(s.RejectedDiscounts, DiscountRejection{
			Code: code, Reason: DiscountCodeCombinationDisallowed,
			Message: strings.Repeat("m", 100),
		})
	}
	url := strings.Repeat(`"`, 512)
	s.WebhookURL, s.Platform = url, url
	require.NoError(t, s.CheckLengths(), "each text is as long as it may be")

	raw, err := text.JSON(s)

	require.NoError(t, err)
	assert.Less(t, len(raw), 26<<10)
}

// The white space around a discount code is no part of it: a coupon's longest
// code is still that code.
func TestACodeIsHeldWithoutTheSpaceAroundIt(t *testing.T) {
	longest := strings.Repeat("Κ", django.MaxCouponLength())
	spaces := strings.Repeat(" ", 50)

	assert.Equal(t, []string{longest, longest + "Χ", ""},
		heldCodes([]string{spaces + longest + spaces,
			spaces + longest + "ΧΧ", spaces}))
}

// One character past each length is refused, by the name the order gives it.
func TestATextLongerThanTheStoreTakesIsRefused(t *testing.T) {
	set := map[string]func(s *Session, text string){
		"firstName":    func(s *Session, v string) { s.Buyer.FirstName = v },
		"lastName":     func(s *Session, v string) { s.Buyer.LastName = v },
		"email":        func(s *Session, v string) { s.Buyer.Email = v },
		"phone":        func(s *Session, v string) { s.Buyer.Phone = v },
		"street":       func(s *Session, v string) { s.Fulfillment.Street = v },
		"addressLine2": func(s *Session, v string) { s.Fulfillment.AddressLine2 = v },
		"city":         func(s *Session, v string) { s.Fulfillment.City = v },
		"zipcode":      func(s *Session, v string) { s.Fulfillment.Zipcode = v },
		"countryId":    func(s *Session, v string) { s.Fulfillment.CountryCode = v },
		"regionId":     func(s *Session, v string) { s.Fulfillment.RegionID = v },
		"shippingProviderCode": func(s *Session, v string) {
			s.Fulfillment.ProviderCode = v
		},
		"acsStationExternalId": func(s *Session, v string) {
			s.Fulfillment.AcsStationExternalID = v
		},
		"acsStationBranch": func(s *Session, v string) {
			s.Fulfillment.AcsStationBranch = v
		},
		"boxnowLockerId": func(s *Session, v string) {
			s.Fulfillment.BoxnowLockerID = v
		},
	}
	for field, most := range map[string]int{
		"firstName": 150, "lastName": 150, "email": 255, "phone": 128,
		"street": 255, "addressLine2": 255, "city": 100, "zipcode": 20,
		"countryId": 2, "regionId": 16, "shippingProviderCode": 32,
		"acsStationExternalId": 32, "acsStationBranch": 32,
		"boxnowLockerId": 64,
	} {
		t.Run(field, func(t *testing.T) {
			s := &Session{}
			set[field](s, strings.Repeat("ώ", most))
			require.NoError(t, s.CheckLengths())

			set[field](s, strings.Repeat("ώ", most+1))
			assert.Equal(t, &django.OverlongError{Parts: []django.Overlong{
				{Field: field, Max: most},
			}}, s.CheckLengths())
		})
	}
}
