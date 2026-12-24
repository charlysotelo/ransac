package ransac

import (
	"errors"
	"iter"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/charlysotelo/ransac/internal"
)

// lineModel is a least-squares y = slope*x + intercept model used by the tests.
type lineModel struct {
	slope, intercept, threshold float64
	fitSizes                    *[]int // records len(points) of every Fit call, if non-nil
}

func (m *lineModel) MinimalFitpoints() uint { return 2 }

func (m *lineModel) Fit(points [][]float64) {
	if m.fitSizes != nil {
		*m.fitSizes = append(*m.fitSizes, len(points))
	}
	var sx, sy, sxy, sxx float64
	n := float64(len(points))
	for _, p := range points {
		sx += p[0]
		sy += p[1]
		sxy += p[0] * p[1]
		sxx += p[0] * p[0]
	}
	m.slope = (n*sxy - sx*sy) / (n*sxx - sx*sx)
	m.intercept = (sy - m.slope*sx) / n
}

func (m *lineModel) IsInlier(p []float64) bool {
	return math.Abs(p[1]-(m.slope*p[0]+m.intercept)) <= m.threshold
}

func (m *lineModel) Copy() *lineModel {
	c := *m
	c.fitSizes = nil
	return &c
}

// nonCopierLine is a Model that does not implement Copier.
type nonCopierLine struct{ lineModel }

// lineWithOutliersFirst returns points on y = 2x + 1, except that the first
// two points are far-off outliers.
func lineWithOutliersFirst() [][]float64 {
	data := [][]float64{{0, 100}, {1, -50}}
	for x := 2.0; x < 20; x++ {
		data = append(data, []float64{x, 2*x + 1})
	}
	return data
}

func assertLine(t *testing.T, m *lineModel) {
	t.Helper()
	if math.Abs(m.slope-2) > 1e-9 || math.Abs(m.intercept-1) > 1e-9 {
		t.Fatalf("got y = %vx + %v, want y = 2x + 1", m.slope, m.intercept)
	}
}

// runWithDeadline fails the test instead of hanging forever.
func runWithDeadline(t *testing.T, d time.Duration, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("ModelFit did not return within %v", d)
		return nil
	}
}

func countingChooser(seq iter.Seq[[]int], count *int) iter.Seq[[]int] {
	return func(yield func([]int) bool) {
		for c := range seq {
			*count++
			if !yield(c) {
				return
			}
		}
	}
}

func TestMaxIterationsEvaluatesEveryHypothesis(t *testing.T) {
	data := lineWithOutliersFirst()
	count := 0
	m := &lineModel{threshold: 0.1}
	err := ModelFit(data, m,
		WithMaxIterations(5),
		WithChooser(countingChooser(internal.OrderedChooser(uint(len(data)), 2), &count)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if count != 5 {
		t.Fatalf("chooser yielded %d hypotheses, want 5", count)
	}
}

func TestFindsModelWhenFirstSampleIsOutliers(t *testing.T) {
	data := lineWithOutliersFirst()
	m := &lineModel{threshold: 0.1}
	err := ModelFit(data, m, WithChooser(internal.OrderedChooser(uint(len(data)), 2)))
	if err != nil {
		t.Fatal(err)
	}
	assertLine(t, m)
}

func TestMaxIterationsOneTerminates(t *testing.T) {
	data := lineWithOutliersFirst()
	err := runWithDeadline(t, 5*time.Second, func() error {
		return ModelFit(data, &lineModel{threshold: 0.1}, WithMaxIterations(1), WithNumberOfWorkers(1))
	})
	if err != nil && !errors.Is(err, ErrNoConsensus) {
		t.Fatal(err)
	}
}

func TestTimeoutReturns(t *testing.T) {
	data := lineWithOutliersFirst()
	m := &lineModel{threshold: 0.1}
	err := runWithDeadline(t, 5*time.Second, func() error {
		return ModelFit(data, m, WithNoMaxIterations(), WithTimeout(50*time.Millisecond), WithNumberOfWorkers(2))
	})
	if err != nil {
		t.Fatal(err)
	}
	assertLine(t, m)
}

func TestRandomChooserCoversAllCombinations(t *testing.T) {
	const N, K = 10, 2
	seen := map[[K]int]int{}
	containsZero := 0
	samples := 0
	for c := range RandomGonumChooser(N, K) {
		if len(c) != K || c[0] == c[1] || c[0] < 0 || c[1] >= N || c[0] > c[1] {
			t.Fatalf("invalid combination %v", c)
		}
		seen[[K]int{c[0], c[1]}]++
		if c[0] == 0 {
			containsZero++
		}
		samples++
		if samples == 5000 {
			break
		}
	}
	if want := N * (N - 1) / 2; len(seen) != want {
		t.Fatalf("saw %d distinct combinations, want all %d", len(seen), want)
	}
	// Each point should appear in about K/N = 20% of samples.
	if frac := float64(containsZero) / float64(samples); frac > 0.3 {
		t.Fatalf("point 0 appears in %.0f%% of samples, want about 20%%", 100*frac)
	}
}

func TestDefaultChooserFindsModelWhenFirstPointIsOutlier(t *testing.T) {
	data := lineWithOutliersFirst()
	for range 20 {
		m := &lineModel{threshold: 0.1}
		if err := ModelFit(data, m); err != nil {
			t.Fatal(err)
		}
		assertLine(t, m)
	}
}

func TestWithRandMakesSamplingReproducible(t *testing.T) {
	data := lineWithOutliersFirst()
	run := func() []float64 {
		var fits []float64
		m := &recordingModel{fits: &fits}
		if err := ModelFit(data, m, WithNumberOfWorkers(1), WithMaxIterations(50),
			WithConsensusSetFit(false), WithRand(rand.New(rand.NewSource(42)))); err != nil {
			t.Fatal(err)
		}
		return fits
	}
	a, b := run(), run()
	if !slices.Equal(a, b) {
		t.Fatalf("same seed gave different samples:\n%v\n%v", a, b)
	}
}

// recordingModel records the x of the first fitted point in each Fit call.
type recordingModel struct {
	lineModel
	fits *[]float64
}

func (m *recordingModel) Fit(points [][]float64) {
	*m.fits = append(*m.fits, points[0][0], points[1][0])
	m.lineModel.Fit(points)
}

func TestNoHypothesisEvaluatedReturnsError(t *testing.T) {
	data := lineWithOutliersFirst()
	var sizes []int
	m := &lineModel{threshold: 0.1, fitSizes: &sizes}
	empty := func(yield func([]int) bool) {}
	err := ModelFit(data, m, WithNumberOfWorkers(1), WithChooser(empty))
	if !errors.Is(err, ErrNoConsensus) {
		t.Fatalf("got error %v, want ErrNoConsensus", err)
	}
	if len(sizes) != 0 {
		t.Fatalf("model was fitted %d times with no hypothesis evaluated", len(sizes))
	}
}

// neverInlier rejects every point.
type neverInlier struct{ lineModel }

func (m *neverInlier) IsInlier([]float64) bool { return false }

func TestNoInliersReturnsErrorAndNeverFitsEmptySet(t *testing.T) {
	data := lineWithOutliersFirst()
	var sizes []int
	m := &neverInlier{lineModel{threshold: 0.1, fitSizes: &sizes}}
	err := ModelFit(data, m, WithNumberOfWorkers(1), WithMaxIterations(10))
	if !errors.Is(err, ErrNoConsensus) {
		t.Fatalf("got error %v, want ErrNoConsensus", err)
	}
	if slices.Contains(sizes, 0) {
		t.Fatal("Fit was called with an empty set of points")
	}
}

func TestChooserThatReusesItsSlice(t *testing.T) {
	data := lineWithOutliersFirst()
	// Like many iterators, this one reuses its output slice between yields.
	reusing := func(yield func([]int) bool) {
		buf := make([]int, 2)
		for c := range internal.OrderedChooser(uint(len(data)), 2) {
			copy(buf, c)
			if !yield(buf) {
				return
			}
		}
	}
	m := &lineModel{threshold: 0.1}
	if err := ModelFit(data, m, WithChooser(reusing), WithNumberOfWorkers(2)); err != nil {
		t.Fatal(err)
	}
	assertLine(t, m)
}

func TestNonCopierModelWorksWithDefaultWorkers(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	data := lineWithOutliersFirst()
	m := &nonCopierLine{lineModel{threshold: 0.1}}
	if err := ModelFit(data, m); err != nil {
		t.Fatal(err)
	}
	assertLine(t, &m.lineModel)

	// Asking explicitly for several workers still needs a Copier.
	if err := ModelFit(data, m, WithNumberOfWorkers(2)); !errors.Is(err, ErrNoModelCopier) {
		t.Fatalf("got error %v, want ErrNoModelCopier", err)
	}
}

func TestMaxIterationsZeroWithTimeoutIsInvalid(t *testing.T) {
	data := lineWithOutliersFirst()
	err := ModelFit(data, &lineModel{threshold: 0.1}, WithTimeout(time.Second), WithMaxIterations(0))
	if !errors.Is(err, ErrMaxIterationsZero) {
		t.Fatalf("got error %v, want ErrMaxIterationsZero", err)
	}
}
