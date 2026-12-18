package bidengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pkg.akt.dev/go/sdkutil"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	dvbeta "pkg.akt.dev/go/node/deployment/v1beta4"
	attrtypes "pkg.akt.dev/go/node/types/attributes/v1"
	rtypes "pkg.akt.dev/go/node/types/resources/v1beta4"
	"pkg.akt.dev/go/node/types/unit"
	"pkg.akt.dev/go/sdl"
	"pkg.akt.dev/go/testutil"

	"github.com/akash-network/provider/cluster/util"
)

func Test_ScalePricingRejectsAllZero(t *testing.T) {
	pricing, err := MakeScalePricing(decimal.Zero, decimal.Zero, make(Storage), decimal.Zero, decimal.Zero)
	require.NotNil(t, err)
	require.Nil(t, pricing)
}

func Test_ScalePricingAcceptsOneForASingleScale(t *testing.T) {
	pricing, err := MakeScalePricing(decimal.NewFromInt(1), decimal.Zero, make(Storage), decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	pricing, err = MakeScalePricing(decimal.Zero, decimal.NewFromInt(1), make(Storage), decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	storageScale := Storage{
		"": decimal.NewFromInt(1),
	}
	pricing, err = MakeScalePricing(decimal.Zero, decimal.Zero, storageScale, decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	pricing, err = MakeScalePricing(decimal.Zero, decimal.Zero, make(Storage), decimal.NewFromInt(1), decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)
}

func defaultGroupSpecCPUMem() *dvbeta.GroupSpec {
	gspec := &dvbeta.GroupSpec{
		Name:         "",
		Requirements: attrtypes.PlacementRequirements{},
		Resources:    make(dvbeta.ResourceUnits, 1),
	}

	cpu := rtypes.CPU{}
	cpu.Units = rtypes.NewResourceValue(11)

	memory := rtypes.Memory{}
	memory.Quantity = rtypes.NewResourceValue(10000)

	clusterResources := rtypes.Resources{
		CPU:    &cpu,
		Memory: &memory,
	}

	price := sdk.NewDecCoin(sdkutil.DenomUact, sdkmath.NewInt(23))
	resource := dvbeta.ResourceUnit{
		Resources: clusterResources,
		Count:     1,
		Price:     price,
	}

	gspec.Resources[0] = resource
	gspec.Resources[0].Endpoints = make([]rtypes.Endpoint, testutil.RandRangeInt(1, 10))
	return gspec
}

func defaultGroupSpec() *dvbeta.GroupSpec {
	gspec := &dvbeta.GroupSpec{
		Name:         "",
		Requirements: attrtypes.PlacementRequirements{},
		Resources:    make(dvbeta.ResourceUnits, 1),
	}

	clusterResources := rtypes.Resources{
		CPU: &rtypes.CPU{
			Units: rtypes.NewResourceValue(11),
		},
		Memory: &rtypes.Memory{
			Quantity: rtypes.NewResourceValue(10000),
		},
		GPU: &rtypes.GPU{
			Units: rtypes.NewResourceValue(0),
		},
		Storage: rtypes.Volumes{
			rtypes.Storage{
				Quantity: rtypes.NewResourceValue(4096),
			},
		},
	}
	price := sdk.NewDecCoin(sdkutil.DenomUact, sdkmath.NewInt(23))
	resource := dvbeta.ResourceUnit{
		Resources: clusterResources,
		Count:     1,
		Price:     price,
	}

	gspec.Resources[0] = resource
	gspec.Resources[0].Endpoints = make([]rtypes.Endpoint, testutil.RandRangeInt(1, 10))
	return gspec
}

func Test_ScalePricingFailsOnOverflow(t *testing.T) {
	storageScale := Storage{
		sdl.StorageEphemeral: decimal.NewFromInt(1),
	}

	pricing, err := MakeScalePricing(decimal.New(math.MaxInt64, 2), decimal.Zero, storageScale, decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	price, err := pricing.CalculatePrice(context.Background(), req)

	require.Equal(t, sdk.DecCoin{}, price)
	require.Equal(t, err, ErrBidQuantityInvalid)
}

func Test_ScalePricingOnCpu(t *testing.T) {
	cpuScale := decimal.NewFromInt(22)

	pricing, err := MakeScalePricing(cpuScale, decimal.Zero, make(Storage), decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpecCPUMem()
	cpuQuantity := uint64(13)
	gspec.Resources[0].CPU.Units = rtypes.NewResourceValue(cpuQuantity)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}

	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	expectedPrice := testutil.ACTDecCoin(t, cpuScale.IntPart()*int64(cpuQuantity))
	require.Equal(t, expectedPrice, price)
}

func Test_ScalePricingOnMemory(t *testing.T) {
	memoryScale := uint64(23)
	memoryPrice := decimal.NewFromInt(int64(memoryScale)).Mul(decimal.NewFromInt(unit.Mi))
	pricing, err := MakeScalePricing(decimal.Zero, memoryPrice, make(Storage), decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpecCPUMem()
	memoryQuantity := uint64(123456)
	gspec.Resources[0].Memory.Quantity = rtypes.NewResourceValue(memoryQuantity)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}

	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	expectedPrice := testutil.ACTDecCoin(t, int64(memoryScale*memoryQuantity)) // nolint: gosec
	require.Equal(t, expectedPrice, price)
}

func Test_ScalePricingOnMemoryLessThanOne(t *testing.T) {
	memoryScale := uint64(1) // 1 uact per megabyte
	memoryPrice := decimal.NewFromInt(int64(memoryScale))
	pricing, err := MakeScalePricing(decimal.Zero, memoryPrice, make(Storage), decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpecCPUMem()
	// Make a resource exactly 1 byte
	memoryQuantity := uint64(1)
	gspec.Resources[0].Memory.Quantity = rtypes.NewResourceValue(memoryQuantity)
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}
	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	expectedPrice, err := sdkmath.LegacyNewDecFromStr("0.0000009536743164")
	require.NoError(t, err)
	require.Equal(t, expectedPrice, price.Amount)

	// Make a resource exactly 1 less byte less than two megabytes
	memoryQuantity = uint64(2*unit.Mi - 1)
	gspec.Resources[0].Memory.Quantity = rtypes.NewResourceValue(memoryQuantity)
	price, err = pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	require.NotNil(t, price)

	expectedPrice, err = sdkmath.LegacyNewDecFromStr("1.9999990463256836")
	require.NoError(t, err)
	require.Equal(t, expectedPrice, price.Amount)

	require.NoError(t, err)
}

func decNearly(t *testing.T, v sdkmath.LegacyDec, expected int64) {
	t.Helper()
	delta, err := sdkmath.LegacyNewDecFromStr("0.00001")
	require.NoError(t, err)

	expectedLow := sdkmath.LegacyNewDec(expected).Sub(delta)
	require.True(t, v.GT(expectedLow), "%v should be greater than %v", v.String(), expectedLow.String())

	expectedHigh := sdkmath.LegacyNewDec(expected).Add(delta)
	require.True(t, v.LT(expectedHigh), "%v should be less than %v", v.String(), expectedHigh.String())
}

func Test_ScalePricingOnStorage(t *testing.T) {
	storageScale := uint64(24)
	storagePrice := Storage{
		sdl.StorageEphemeral: decimal.NewFromInt(int64(storageScale)).Mul(decimal.NewFromInt(unit.Mi)),
	}

	pricing, err := MakeScalePricing(decimal.Zero, decimal.Zero, storagePrice, decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpec()
	storageQuantity := uint64(98765)
	gspec.Resources[0].Resources.Storage[0].Quantity = rtypes.NewResourceValue(storageQuantity)
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}
	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	decNearly(t, price.Amount, int64(storageScale*storageQuantity)) // nolint: gosec
}

func Test_ScalePricingByCountOfResources(t *testing.T) {
	storageScale := uint64(3)
	storagePrice := Storage{
		sdl.StorageEphemeral: decimal.NewFromInt(int64(storageScale)).Mul(decimal.NewFromInt(unit.Mi)),
	}

	pricing, err := MakeScalePricing(decimal.Zero, decimal.Zero, storagePrice, decimal.Zero, decimal.Zero)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpec()
	storageQuantity := uint64(111)
	gspec.Resources[0].Resources.Storage[0].Quantity = rtypes.NewResourceValue(storageQuantity)
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}
	firstPrice, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, err)
	decNearly(t, firstPrice.Amount, int64(storageScale*storageQuantity)) // nolint: gosec

	gspec.Resources[0].Count = 2
	secondPrice, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	decNearly(t, secondPrice.Amount, 2*int64(storageScale*storageQuantity)) // nolint: gosec
}

func Test_ScalePricingRAMVolumeAsMemory(t *testing.T) {
	memoryScale := int64(5)
	pricing, err := MakeScalePricing(decimal.Zero, decimal.NewFromInt(memoryScale), Storage{
		sdl.StorageEphemeral: decimal.NewFromInt(1),
	}, decimal.Zero, decimal.Zero)
	require.NoError(t, err)

	gspec := defaultGroupSpecCPUMem()
	gspec.Resources[0].Memory.Quantity = rtypes.NewResourceValue(2 * unit.Mi)
	gspec.Resources[0].Storage = rtypes.Volumes{
		{
			Name:     "shm",
			Quantity: rtypes.NewResourceValue(8 * unit.Mi),
			Attributes: attrtypes.Attributes{
				{Key: sdl.StorageAttributePersistent, Value: "false"},
				{Key: sdl.StorageAttributeClass, Value: sdl.StorageClassRAM},
			},
		},
	}
	gspec.Resources[0].Count = 3

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}
	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	// the RAM volume is memory: (2 + 8) MiB * 3 replicas * memoryScale
	require.Equal(t, testutil.ACTDecCoin(t, 10*3*memoryScale), price)
}

func Test_ScalePricingForIPs(t *testing.T) {
	ipPriceInt := int64(testutil.RandRangeInt(100, 1000))
	ipPrice := decimal.NewFromInt(ipPriceInt)

	pricing, err := MakeScalePricing(decimal.Zero, decimal.Zero, Storage{
		sdl.StorageEphemeral: decimal.Zero,
	}, decimal.Zero, ipPrice)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpec()
	gspec.Resources[0].Endpoints = append(gspec.Resources[0].Endpoints, rtypes.Endpoint{
		Kind:           rtypes.Endpoint_LEASED_IP,
		SequenceNumber: 1367,
	})

	require.Equal(t, uint(1), util.GetEndpointQuantityOfResourceGroup(gspec, rtypes.Endpoint_LEASED_IP))
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}
	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, err)
	decNearly(t, price.Amount, ipPriceInt)

	gspec.Resources[0].Endpoints = append(gspec.Resources[0].Endpoints, rtypes.Endpoint{
		Kind:           rtypes.Endpoint_LEASED_IP,
		SequenceNumber: 1368,
	})
	require.Equal(t, uint(2), util.GetEndpointQuantityOfResourceGroup(gspec, rtypes.Endpoint_LEASED_IP))
	price, err = pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, err)
	decNearly(t, price.Amount, 2*ipPriceInt)

	gspec.Resources[0].Count = 33 // any number greater than 1 works here
	price, err = pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	decNearly(t, price.Amount, 2*ipPriceInt)
}

func Test_ScriptPricingRejectsEmptyStringForPath(t *testing.T) {
	pricing, err := MakeShellScriptPricing("", 1, 30000*time.Millisecond)
	require.NotNil(t, err)
	require.Nil(t, pricing)
	require.Contains(t, err.Error(), "empty string")
}

func Test_ScriptPricingRejectsProcessLimitOfZero(t *testing.T) {
	pricing, err := MakeShellScriptPricing("a", 0, 30000*time.Millisecond)
	require.NotNil(t, err)
	require.Nil(t, pricing)
	require.Contains(t, err.Error(), "process limit")
}

func Test_ScriptPricingRejectsTimeoutOfZero(t *testing.T) {
	pricing, err := MakeShellScriptPricing("a", 1, 0*time.Millisecond)
	require.NotNil(t, err)
	require.Nil(t, pricing)
	require.Contains(t, err.Error(), "runtime limit")
}

func Test_ScriptPricingFailsWhenScriptDoesNotExist(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}
	_, err = pricing.CalculatePrice(context.Background(), req)
	require.IsType(t, &os.PathError{}, errors.Unwrap(err))
}

func Test_ScriptPricingFailsWhenScriptExitsNonZero(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\nexit 1")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	_, err = pricing.CalculatePrice(context.Background(), req)
	require.IsType(t, &exec.ExitError{}, errors.Unwrap(err))
}

func Test_ScriptPricingFailsWhenScriptExitsWithoutWritingResultToStdout(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	_, err = pricing.CalculatePrice(context.Background(), req)
	require.ErrorIs(t, err, io.EOF)
}

func Test_ScriptPricingFailsWhenScriptWritesZeroResult(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\necho 0\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	_, err = pricing.CalculatePrice(context.Background(), req)
	require.Equal(t, ErrBidZero, err)
}

func Test_ScriptPricingFailsWhenScriptWritesNegativeResult(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\necho -1\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	_, err = pricing.CalculatePrice(context.Background(), req)
	require.Equal(t, ErrBidQuantityInvalid, err)
}

func Test_ScriptPricingWhenScriptWritesFractionalResult(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\necho 1.5\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	result, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	expectedPrice, err := sdkmath.LegacyNewDecFromStr("1.5")
	require.NoError(t, err)
	require.Equal(t, result.Amount, expectedPrice)
}

func Test_ScriptPricingFailsWhenScriptWritesOverflowResult(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	// Write the maximum value, followed by zero, so it is 10x
	_, err = fmt.Fprintf(fout, "#!/bin/sh\necho %s0\nexit 0", sdkmath.LegacyMaxSortableDec.String())
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	_, err = pricing.CalculatePrice(context.Background(), req)
	require.ErrorIs(t, err, ErrBidQuantityInvalid)
}

func Test_ScriptPricingReturnsResultFromScript(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	// Value must not have a decimal
	_, err = fout.WriteString("#!/bin/sh\necho 132\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, sdkutil.DenomUact, price.Denom)
	require.Equal(t, sdkmath.LegacyNewDec(132), price.Amount)
}

func Test_ScriptPricingDoesNotExhaustSemaphore(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\necho 1\nexit 0")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 10, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	// run the script lots of time to make sure the channel used
	// as a semaphore always has things returned to it
	for i := 0; i != 111; i++ {
		req := Request{
			Owner: testutil.AccAddress(t).String(),
			GSpec: defaultGroupSpec(),
		}

		_, err = pricing.CalculatePrice(context.Background(), req)
		require.NoError(t, err)
	}
}

func Test_ScriptPricingStopsByContext(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/sh\nsleep 4\n")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 10, 5000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}
	_, err = pricing.CalculatePrice(ctx, req)
	require.Error(t, err)
	require.Equal(t, context.Canceled, err)
}

func Test_ScriptPricingStopsByTimeout(t *testing.T) {
	_, err := os.Stat("/bin/bash")
	if os.IsNotExist(err) {
		t.Skip("cannot run without bash shell")
	}
	require.NoError(t, err)
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	_, err = fout.WriteString("#!/bin/bash\nsleep 10\n")
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 10, 1*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	ctx := context.Background()
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: defaultGroupSpec(),
	}

	_, err = pricing.CalculatePrice(ctx, req)
	require.Error(t, err)
	require.Equal(t, context.DeadlineExceeded, err)
}

func Test_ScriptPricingWritesJsonToStdin(t *testing.T) {
	tempdir := t.TempDir()

	scriptPath := path.Join(tempdir, "test_script.sh")
	jsonPath := path.Join(tempdir, "stdin.json")
	fout, err := os.OpenFile(scriptPath, os.O_WRONLY|os.O_CREATE, os.ModePerm)
	require.NoError(t, err)
	// Use cat to dump stdin into a file
	_, err = fmt.Fprintf(fout, "#!/bin/sh\ncat > %q\necho 1\nexit 0", jsonPath)
	require.NoError(t, err)
	err = fout.Close()
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpec()
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}

	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, sdkutil.DenomUact, price.Denom)
	require.Equal(t, sdkmath.LegacyNewDec(1), price.Amount)
	// Open the file and make sure it has the JSON
	fin, err := os.Open(jsonPath)
	require.NoError(t, err)
	defer func() {
		_ = fin.Close()
	}()
	decoder := json.NewDecoder(fin)
	data := dataForScript{}
	err = decoder.Decode(&data)
	require.NoError(t, err)

	require.Len(t, data.Resources, len(gspec.Resources))

	for i, r := range gspec.Resources {
		require.Equal(t, r.CPU.Units.Val.Uint64(), data.Resources[i].CPU)
		require.Equal(t, r.Memory.Quantity.Val.Uint64(), data.Resources[i].Memory)
		require.Equal(t, r.Storage[0].Quantity.Val.Uint64(), data.Resources[i].Storage[0].Size)
		require.Equal(t, r.Count, data.Resources[i].Count)
		require.Equal(t, len(r.Endpoints), data.Resources[i].EndpointQuantity)
		require.Equal(t, util.GetEndpointQuantityOfResourceUnits(r.Resources, rtypes.Endpoint_LEASED_IP), data.Resources[i].IPLeaseQuantity)
	}
}

func Test_ScriptPricingFromScript(t *testing.T) {
	expectedPrice := fmt.Sprintf("%.*f", DefaultPricePrecision, 242.2)

	scriptPath, err := filepath.Abs("../script/usd_pricing_oracle.sh")
	require.NoError(t, err)

	pricing, err := MakeShellScriptPricing(scriptPath, 1, 30000*time.Millisecond)
	require.NoError(t, err)
	require.NotNil(t, pricing)

	gspec := defaultGroupSpec()
	gspec.Resources[0].Endpoints = make(rtypes.Endpoints, 7)
	req := Request{
		Owner: testutil.AccAddress(t).String(),
		GSpec: gspec,
	}

	price, err := pricing.CalculatePrice(context.Background(), req)
	require.NoError(t, err)
	amount, err := sdkmath.LegacyNewDecFromStr(expectedPrice)
	require.NoError(t, err)

	require.Equal(t, sdk.NewDecCoinFromDec(sdkutil.DenomUact, amount).String(), price.String())
}

func TestRationalToIntConversion(t *testing.T) {
	x := ceilBigRatToBigInt(big.NewRat(0, 1))
	require.Equal(t, big.NewInt(0), x)

	y := ceilBigRatToBigInt(big.NewRat(1, 1))
	require.Equal(t, big.NewInt(1), y)

	z := ceilBigRatToBigInt(big.NewRat(1, 2))
	require.Equal(t, big.NewInt(1), z)

	a := ceilBigRatToBigInt(big.NewRat(3, 2))
	require.Equal(t, big.NewInt(2), a)
}

func Test_parseGPU_LastAttribute(t *testing.T) {
	gpu := rtypes.GPU{
		Units: rtypes.ResourceValue{
			Val: sdkmath.NewInt(111),
		},
		Attributes: attrtypes.Attributes{
			{
				Key:   "vendor/nvidia/model/a100",
				Value: "true",
			},
			{
				Key:   "vendor/nvidia/model/v100",
				Value: "true",
			},
			{
				Key:   "vendor/nvidia/model/h100",
				Value: "true",
			},
		},
	}

	e := parseGPU(&gpu)

	v, ok := e.Attributes.Vendor["nvidia"]
	require.True(t, ok)

	assert.Equal(t, "h100", v.Model)
}

func Test_newDataForScript_GPUWildcard(t *testing.T) {
	cases := []struct {
		desc string
		r    Request
		gpu  gpuElement
	}{
		{
			desc: "wildcard and allocated resources",
			r: Request{
				GSpec: &dvbeta.GroupSpec{
					Resources: dvbeta.ResourceUnits{
						{
							Price: sdk.NewDecCoin("denom", sdkmath.NewInt(111)),
							Resources: rtypes.Resources{
								CPU: &rtypes.CPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								Memory: &rtypes.Memory{
									Quantity: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								GPU: &rtypes.GPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
									Attributes: attrtypes.Attributes{
										{
											Key:   "vendor/nvidia/model/*",
											Value: "true",
										},
									},
								},
							},
						},
					},
				},
				AllocatedResources: dvbeta.ResourceUnits{
					{
						Resources: rtypes.Resources{
							ID: 111,
							CPU: &rtypes.CPU{
								Units: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
							},
							Memory: &rtypes.Memory{
								Quantity: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
							},
							GPU: &rtypes.GPU{
								Units: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
								Attributes: attrtypes.Attributes{
									{
										Key:   "vendor/nvidia/model/a100",
										Value: "true",
									},
								},
							},
						},
					},
				},
			},
			gpu: gpuElement{
				Units: 111,
				Attributes: gpuAttributes{
					Vendor: map[string]gpuVendorAttributes{
						"nvidia": {Model: "a100"},
					},
				},
			},
		},
		{
			desc: "wildcard and no reservation value",
			r: Request{
				GSpec: &dvbeta.GroupSpec{
					Resources: dvbeta.ResourceUnits{
						{
							Price: sdk.NewDecCoin("denom", sdkmath.NewInt(111)),
							Resources: rtypes.Resources{
								CPU: &rtypes.CPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								Memory: &rtypes.Memory{
									Quantity: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								GPU: &rtypes.GPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
									Attributes: attrtypes.Attributes{
										{
											Key:   "vendor/nvidia/model/*",
											Value: "true",
										},
									},
								},
							},
						},
					},
				},
			},
			gpu: gpuElement{
				Units: 111,
				Attributes: gpuAttributes{
					Vendor: map[string]gpuVendorAttributes{
						"nvidia": {Model: "*"},
					},
				},
			},
		},
		{
			desc: "no wildcard and reservation value",
			r: Request{
				GSpec: &dvbeta.GroupSpec{
					Resources: dvbeta.ResourceUnits{
						{
							Price: sdk.NewDecCoin("denom", sdkmath.NewInt(111)),
							Resources: rtypes.Resources{
								CPU: &rtypes.CPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								Memory: &rtypes.Memory{
									Quantity: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
								},
								GPU: &rtypes.GPU{
									Units: rtypes.ResourceValue{
										Val: sdkmath.NewInt(111),
									},
									Attributes: attrtypes.Attributes{
										{
											Key:   "vendor/nvidia/model/h100",
											Value: "true",
										},
									},
								},
							},
						},
					},
				},
				AllocatedResources: dvbeta.ResourceUnits{
					{
						Resources: rtypes.Resources{
							ID: 111,
							CPU: &rtypes.CPU{
								Units: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
							},
							Memory: &rtypes.Memory{
								Quantity: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
							},
							GPU: &rtypes.GPU{
								Units: rtypes.ResourceValue{
									Val: sdkmath.NewInt(111),
								},
								Attributes: attrtypes.Attributes{
									{
										Key:   "vendor/nvidia/model/a100",
										Value: "true",
									},
								},
							},
						},
					},
				},
			},
			gpu: gpuElement{
				Units: 111,
				Attributes: gpuAttributes{
					Vendor: map[string]gpuVendorAttributes{
						"nvidia": {Model: "h100"},
					},
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			d := newDataForScript(c.r)
			assert.NotEmpty(t, d)
		})
	}
}
