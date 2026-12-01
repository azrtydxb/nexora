package proposal

import "context"

// HostedZonesForTest exposes the hosted-zone query of the RPZ validation.
func (v *Validator) HostedZonesForTest(ctx context.Context) ([]string, error) {
	return v.hostedZones(ctx)
}
