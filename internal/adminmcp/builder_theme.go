package adminmcp

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Theme colour scale generation: Go port of the storefront's
// shared/utils/oklch.ts, shared/theme/scale.ts and shared/theme/editing.ts,
// held to testdata/fixtures/storefront/theme-scale-cases.json.

var hexColorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

var themeShades = []string{
	"50", "100", "200", "300", "400", "500", "600", "700", "800", "900", "950",
}

type shadeProfile struct {
	l, c float64
}

var themeScaleProfile = map[string]shadeProfile{
	"50":  {l: 0.977, c: 0.082},
	"100": {l: 0.950, c: 0.198},
	"200": {l: 0.905, c: 0.380},
	"300": {l: 0.840, c: 0.628},
	"400": {l: 0.754, c: 0.860},
	"500": {l: 0.683, c: 0.950},
	"600": {l: 0.598, c: 0.931},
	"700": {l: 0.515, c: 0.814},
	"800": {l: 0.446, c: 0.670},
	"900": {l: 0.395, c: 0.538},
	"950": {l: 0.278, c: 0.380},
}

type vec3 [3]float64
type mat3 [3]vec3

var (
	linearSrgbToXYZ = mat3{
		{506752.0 / 1228815.0, 87881.0 / 245763.0, 12673.0 / 70218.0},
		{87098.0 / 409605.0, 175762.0 / 245763.0, 12673.0 / 175545.0},
		{7918.0 / 409605.0, 87881.0 / 737289.0, 1001167.0 / 1053270.0},
	}
	xyzToLinearSrgb = mat3{
		{12831.0 / 3959.0, -329.0 / 214.0, -1974.0 / 3959.0},
		{-851781.0 / 878810.0, 1648619.0 / 878810.0, 36519.0 / 878810.0},
		{705.0 / 12673.0, -2585.0 / 12673.0, 705.0 / 667.0},
	}
	xyzToLMS = mat3{
		{0.8190224379967030, 0.3619062600528904, -0.1288737815209879},
		{0.0329836539323885, 0.9292868615863434, 0.0361446663506424},
		{0.0481771893596242, 0.2642395317527308, 0.6335478284694309},
	}
	lmsToOklab = mat3{
		{0.2104542683093140, 0.7936177747023054, -0.0040720430116193},
		{1.9779985324311684, -2.4285922420485799, 0.4505937096174110},
		{0.0259040424655478, 0.7827717124575296, -0.8086757549230774},
	}
	lmsToXYZ = mat3{
		{1.2268798758459243, -0.5578149944602171, 0.2813910456659647},
		{-0.0405757452148008, 1.1122868032803170, -0.0717110580655164},
		{-0.0763729366746601, -0.4214933324022432, 1.5869240198367816},
	}
	oklabToLMS = mat3{
		{1.0000000000000000, 0.3963377773761749, 0.2158037573099136},
		{1.0000000000000000, -0.1055613458156586, -0.0638541728258133},
		{1.0000000000000000, -0.0894841775298119, -1.2914855480194092},
	}
)

const (
	achromaticChroma    = 0.000004
	justNoticeableDiff  = 0.02
	gamutMappingEpsilon = 0.0001
)

type oklch struct {
	l, c, h float64
}

func mulMat(m mat3, v vec3) vec3 {
	return vec3{
		m[0][0]*v[0] + m[0][1]*v[1] + m[0][2]*v[2],
		m[1][0]*v[0] + m[1][1]*v[1] + m[1][2]*v[2],
		m[2][0]*v[0] + m[2][1]*v[1] + m[2][2]*v[2],
	}
}

func mapVec(v vec3, f func(float64) float64) vec3 {
	return vec3{f(v[0]), f(v[1]), f(v[2])}
}

func sign(x float64) float64 {
	if x > 0 {
		return 1
	}
	if x < 0 {
		return -1
	}
	return 0
}

func linearSrgb(channel float64) float64 {
	mag := math.Abs(channel)
	if mag <= 0.04045 {
		return channel / 12.92
	}
	return sign(channel) * math.Pow((mag+0.055)/1.055, 2.4)
}

func gammaSrgb(channel float64) float64 {
	mag := math.Abs(channel)
	if mag > 0.0031308 {
		return sign(channel) * (1.055*math.Pow(mag, 1.0/2.4) - 0.055)
	}
	return 12.92 * channel
}

func xyzToOklab(xyz vec3) vec3 {
	return mulMat(lmsToOklab, mapVec(mulMat(xyzToLMS, xyz), math.Cbrt))
}

func oklabToXYZ(oklab vec3) vec3 {
	return mulMat(lmsToXYZ, mapVec(mulMat(oklabToLMS, oklab), func(x float64) float64 {
		return x * x * x
	}))
}

func oklabOfSrgb(rgb vec3) vec3 {
	return xyzToOklab(mulMat(linearSrgbToXYZ, mapVec(rgb, linearSrgb)))
}

func srgbToOklch(rgb vec3) oklch {
	lab := oklabOfSrgb(rgb)
	c := math.Hypot(lab[1], lab[2])
	hue := math.Atan2(lab[2], lab[1]) * 180.0 / math.Pi
	h := math.NaN()
	if c > achromaticChroma {
		h = math.Mod(hue+360.0, 360.0)
	}
	return oklch{l: lab[0], c: c, h: h}
}

func oklchToOklab(c oklch) vec3 {
	h := c.h
	if math.IsNaN(h) {
		h = 0
	}
	rad := h * math.Pi / 180.0
	return vec3{c.l, c.c * math.Cos(rad), c.c * math.Sin(rad)}
}

func oklchToSrgb(c oklch) vec3 {
	return mapVec(mulMat(xyzToLinearSrgb, oklabToXYZ(oklchToOklab(c))), gammaSrgb)
}

func inGamut(rgb vec3) bool {
	return rgb[0] >= 0 && rgb[0] <= 1 &&
		rgb[1] >= 0 && rgb[1] <= 1 &&
		rgb[2] >= 0 && rgb[2] <= 1
}

func clipSrgb(rgb vec3) vec3 {
	return mapVec(rgb, func(x float64) float64 {
		return min(1.0, max(0.0, x))
	})
}

func deltaEok(a, b vec3) float64 {
	d0, d1, d2 := a[0]-b[0], a[1]-b[1], a[2]-b[2]
	return math.Sqrt(d0*d0 + d1*d1 + d2*d2)
}

func gamutMapToSrgb(origin oklch) vec3 {
	if origin.l >= 1 {
		return vec3{1, 1, 1}
	}
	if origin.l <= 0 {
		return vec3{0, 0, 0}
	}
	if srgb := oklchToSrgb(origin); inGamut(srgb) {
		return srgb
	}
	current := origin
	clipped := clipSrgb(oklchToSrgb(current))
	if deltaEok(oklabOfSrgb(clipped), oklchToOklab(current)) < justNoticeableDiff {
		return clipped
	}
	lo, hi := 0.0, origin.c
	minInGamut := true
	for hi-lo > gamutMappingEpsilon {
		current.c = (lo + hi) / 2.0
		if minInGamut && inGamut(oklchToSrgb(current)) {
			lo = current.c
			continue
		}
		clipped = clipSrgb(oklchToSrgb(current))
		diff := deltaEok(oklabOfSrgb(clipped), oklchToOklab(current))
		if diff < justNoticeableDiff {
			if justNoticeableDiff-diff < gamutMappingEpsilon {
				return clipped
			}
			minInGamut = false
			lo = current.c
		} else {
			hi = current.c
		}
	}
	return clipped
}

func srgbFromHex(hex string) vec3 {
	parse := func(start int) float64 {
		v, _ := strconv.ParseInt(hex[start:start+2], 16, 64)
		return float64(v) / 255.0
	}
	return vec3{parse(1), parse(3), parse(5)}
}

func hexFromSrgb(rgb vec3) string {
	c := clipSrgb(rgb)
	return fmt.Sprintf("#%02x%02x%02x",
		int(math.Round(c[0]*255)),
		int(math.Round(c[1]*255)),
		int(math.Round(c[2]*255)),
	)
}

func nearestThemeShade(lightness float64) string {
	nearest := themeShades[0]
	best := math.Abs(themeScaleProfile[nearest].l - lightness)
	for _, shade := range themeShades[1:] {
		if d := math.Abs(themeScaleProfile[shade].l - lightness); d < best {
			nearest = shade
			best = d
		}
	}
	return nearest
}

// themeScaleFrom computes the eleven Nuxt UI shades (50..950) from a #RRGGBB
// colour, matching the storefront's themeScaleFrom.
func themeScaleFrom(source string) map[string]string {
	color := srgbToOklch(srgbFromHex(source))
	anchor := nearestThemeShade(color.l)
	chroma := color.c / themeScaleProfile[anchor].c
	out := make(map[string]string, len(themeShades))
	for _, shade := range themeShades {
		if shade == anchor {
			out[shade] = strings.ToLower(source)
			continue
		}
		p := themeScaleProfile[shade]
		out[shade] = hexFromSrgb(gamutMapToSrgb(oklch{
			l: p.l,
			c: chroma * p.c,
			h: color.h,
		}))
	}
	return out
}

// withScaleColour updates primary, secondary or neutral in scheme with its
// source and computed scale. When primary changes and actionLinked is true,
// action is updated to the catalogue's actionShade for that scheme; it
// returns false without modifying scheme if actionShade is missing or not a
// valid shade.
func withScaleColour(
	scheme map[string]any, colour, source, actionShade string,
) bool {
	scale := themeScaleFrom(source)
	var actionHex string
	updateAction := false
	if colour == "primary" {
		if linked, ok := scheme["actionLinked"].(bool); ok && linked {
			hex, ok := scale[actionShade]
			if !ok {
				return false
			}
			actionHex = hex
			updateAction = true
		}
	}
	scaleAny := make(map[string]any, len(scale))
	for k, v := range scale {
		scaleAny[k] = v
	}
	scheme[colour] = map[string]any{
		"source": strings.ToLower(source),
		"scale":  scaleAny,
	}
	if updateAction {
		scheme["action"] = actionHex
	}
	return true
}
