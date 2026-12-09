package api

import (
	"context"
	"sync/atomic"
	"testing"

	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/scaletozero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingController struct{ disables, enables atomic.Int32 }

func (c *countingController) Disable(context.Context) error { c.disables.Add(1); return nil }
func (c *countingController) Enable(context.Context) error  { c.enables.Add(1); return nil }

func TestHoldScaleToZero(t *testing.T) {
	ctrl := &countingController{}
	s := &ApiService{stzHold: scaletozero.NewTimedHold(ctrl)}
	seconds := func(n int) oapi.HoldScaleToZeroRequestObject {
		return oapi.HoldScaleToZeroRequestObject{Body: &oapi.ScaleToZeroHoldRequest{Seconds: &n}}
	}

	for _, req := range []oapi.HoldScaleToZeroRequestObject{{}, seconds(5), seconds(1 << 62)} {
		resp, err := s.HoldScaleToZero(t.Context(), req)
		require.NoError(t, err)
		assert.IsType(t, oapi.HoldScaleToZero204Response{}, resp)
	}
	assert.EqualValues(t, 1, ctrl.disables.Load(), "calls share one hold")
	assert.EqualValues(t, 0, ctrl.enables.Load())

	for _, n := range []int{0, -1} {
		resp, err := s.HoldScaleToZero(t.Context(), seconds(n))
		require.NoError(t, err)
		assert.IsType(t, oapi.HoldScaleToZero400JSONResponse{}, resp)
	}
}
