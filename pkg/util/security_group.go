package util

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// SecurityGroupNames splits a legacy interface annotation exactly as the
// allocator does. Both commas and whitespace separate group names.
func SecurityGroupNames(annotation string) []string {
	return strings.FieldsFunc(annotation, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
}

type securityGroupTierValidationError struct {
	invalidTier int
}

func (s *securityGroupTierValidationError) Error() string {
	return fmt.Sprintf("SecurityGroupTier %d invalid. It must be in range [%d,%d]", s.invalidTier, SecurityGroupAPITierMinimum, SecurityGroupAPITierMaximum)
}

func (s *securityGroupTierValidationError) Is(err error) bool {
	if sgError, ok := errors.AsType[*securityGroupTierValidationError](err); ok {
		return sgError.invalidTier == s.invalidTier
	}
	return false
}

func ValidateSecurityGroupTier(securityGroupAPITier int) error {
	if securityGroupAPITier < SecurityGroupAPITierMinimum || securityGroupAPITier > SecurityGroupAPITierMaximum {
		return &securityGroupTierValidationError{invalidTier: securityGroupAPITier}
	}
	return nil
}

func ConvertSGTierToOvnTier(securityGroupTier int) int {
	return securityGroupTier + SecurityGroupOvnTierBase
}
