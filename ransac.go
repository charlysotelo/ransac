// Package ransac implements random sample consensus (RANSAC)
//
// See https://en.wikipedia.org/wiki/Random_sample_consensus
package ransac

import (
	"context"
	"fmt"
	"iter"
	"math/rand"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/charlysotelo/ransac/internal"
)

// Model is RANSAC's interface to your model implementation
// The type parameter R is your number type for your model (typically float64)
type Model[R internal.Number] interface {
	MinimalFitpoints() uint // Minimal number of points needed to fit the model (e.g. 2 for line)
	Fit([][]R)              // Modifies internal state of model
	IsInlier([]R) bool      // Returns true if the point is an inlier
}

// See CopyableModel
type Copier[T any] interface {
	Copy() T
}

// CopyableModel represents a Model with a Copy() method. Since this
// RASNAC implementation modifies the internal state of a Model when it is fitted,
// each goroutine requires its own distinct model copy
type CopyableModel[R internal.Number, M Model[R]] interface {
	Model[R]
	Copier[M]
}

type terminationCondition int

const (
	// Termination condition
	MaxIterations terminationCondition = 1 << iota // Maximum number of iterations
	TimeLimit
)

type (
	problem[R internal.Number, M Model[R]] struct {
		pNonGenericFields
		pGenericFields[R, M]
	}

	pNonGenericFields struct {
		terminationCondition terminationCondition // Termination condition
		maxIterations        uint                 // Maximum number of iterations
		minInliers           uint                 // Minimum number of inliers to accept the model
		timeLimit            time.Duration        // Time limit for the algorithm
		chooser              iter.Seq[[]int]      // Chooses a random subset of points
		numberOfWorkers      uint                 // Number of workers to use for parallel processing
		numberOfWorkersSet   bool                 // Whether the user chose numberOfWorkers
		doConsensusSetFit    bool                 // Whether to fit the model to the consensus set
		localRand            *rand.Rand           // useful for overrides in tests
	}

	pGenericFields[R internal.Number, M Model[R]] struct {
		data  [][]R // Data points
		model M
	}
)

func (p *problem[R, M]) shouldTerminate(iterationCount uint) bool {
	if p.terminationCondition&MaxIterations == 0 {
		return false
	}

	return iterationCount >= p.maxIterations
}

func selectSubset[R internal.Number](set [][]R, subset [][]R, indeces []int) {
	i := 0
	for _, index := range indeces {
		subset[i] = set[index]
		i++
	}
}

type workerResult struct {
	indeces []int
	score   uint
}

func (p *problem[R, M]) worker(model Model[R], jobs <-chan []int, results chan<- workerResult, ctx context.Context, wg *sync.WaitGroup) {
	defer wg.Done()
	var result workerResult
	// Pre-allocate memory for hypothetical inliers
	hypotheticalInliers := make([][]R, model.MinimalFitpoints())
	for i := range hypotheticalInliers {
		hypotheticalInliers[i] = make([]R, len(p.data[0]))
	}

	for {

		// Timeout/Cancel check
		// Split into two so we always check for cancelation
		select {
		case <-ctx.Done():
			results <- result
			return
		default:
		}

		var indeces []int
		var ok bool
		select {
		case <-ctx.Done():
			results <- result
			return
		case indeces, ok = <-jobs:
			if !ok {
				results <- result
				return
			}
		}

		// for indeces := range jobs {
		// Fit model to hypothetical inliers
		selectSubset(p.data, hypotheticalInliers, indeces)
		model.Fit(hypotheticalInliers)

		// Count members in consensus set
		consensus := uint(0)
		for _, point := range p.data {
			if model.IsInlier(point) {
				consensus++
			}
		}

		// Keep track of the best hypothesis
		if consensus >= result.score {
			result.score = consensus
			result.indeces = indeces
		}
	}
}

func (p *problem[R, M]) modelFit(model CopyableModel[R, M]) error {
	// Create worker pool
	jobs := make(chan []int, p.numberOfWorkers)
	results := make(chan workerResult, p.numberOfWorkers)

	var ctx context.Context
	var cancel context.CancelFunc
	if p.terminationCondition&TimeLimit != 0 {
		ctx, cancel = context.WithTimeout(context.Background(), p.timeLimit)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(int(p.numberOfWorkers))
	for range p.numberOfWorkers {
		go p.worker(model.Copy(), jobs, results, ctx, &wg)
	}

	iterationCount := uint(0)
produce:
	for hypotheticalInliersIndeces := range p.chooser {
		// Copy the indices: a chooser may reuse its slice between yields,
		// and the workers keep the indices of their best hypothesis
		select {
		case jobs <- slices.Clone(hypotheticalInliersIndeces):
		case <-ctx.Done():
			// Workers stop receiving once the time limit is reached
			break produce
		}
		iterationCount++

		if p.shouldTerminate(iterationCount) {
			break
		}
	}
	close(jobs)
	wg.Wait()
	close(results)

	// Gather best result
	var bestHypothesisIndeces []int
	bestHypothesisScore := uint(0)
	for result := range results {
		if result.score > bestHypothesisScore {
			bestHypothesisScore = result.score
			bestHypothesisIndeces = result.indeces
		}
	}

	// No hypothesis was evaluated, or none reached the minimum number of inliers
	if bestHypothesisIndeces == nil || bestHypothesisScore < p.minInliers {
		return ErrNoConsensus
	}

	// Fit the model to the best hypothesis
	bestHypothesis := make([][]R, model.MinimalFitpoints())
	for i := range len(bestHypothesis) {
		bestHypothesis[i] = make([]R, len(p.data[0]))
	}
	selectSubset(p.data, bestHypothesis, bestHypothesisIndeces)
	model.Fit(bestHypothesis)

	if !p.doConsensusSetFit {
		return nil
	}

	// Collect the consensus set
	consensusSet := make([][]R, 0, bestHypothesisScore)
	for _, point := range p.data {
		if model.IsInlier(point) {
			consensusSet = append(consensusSet, point)
		}
	}

	// Fit the model to consensus set. Keep the best hypothesis' fit if the
	// consensus set is too small to fit (e.g. a non-deterministic model)
	if uint(len(consensusSet)) < model.MinimalFitpoints() {
		return nil
	}
	model.Fit(consensusSet)
	return nil
}

// copyStub is a stub for the ModelCopier interface
// It is used when the model does not implement ModelCopier
// It simply returns the original model when Copy() is called
type copyStub[R internal.Number, M Model[R]] struct {
	Model M
}

func (c *copyStub[R, M]) MinimalFitpoints() uint {
	return c.Model.MinimalFitpoints()
}

func (c *copyStub[R, M]) Fit(points [][]R) {
	c.Model.Fit(points)
}
func (c *copyStub[R, M]) IsInlier(point []R) bool {
	return c.Model.IsInlier(point)
}
func (c *copyStub[R, M]) Copy() M {
	return c.Model
}

func (p *problem[R, M]) validateParams() error {
	if p.minInliers == 0 {
		return ErrMinInliersZero
	}
	if p.minInliers > uint(len(p.data)) {
		return ErrMinInliers
	}
	if p.numberOfWorkers == 0 {
		return ErrNumWorkersZero
	}
	if p.terminationCondition&MaxIterations != 0 && p.maxIterations == 0 {
		return ErrMaxIterationsZero
	}
	return nil
}

func getDefaultProblem[R internal.Number, M Model[R]](data [][]R, model M) *problem[R, M] {
	p := &problem[R, M]{}
	p.terminationCondition = MaxIterations
	p.maxIterations = 1000
	p.minInliers = model.MinimalFitpoints()
	p.numberOfWorkers = uint(runtime.GOMAXPROCS(0))
	p.data = data
	p.model = model
	p.doConsensusSetFit = true
	return p
}

// ModelFit fits the model to the supplied data using RANSAC
func ModelFit[R internal.Number, M Model[R]](data [][]R, model M, options ...any) error {
	p := getDefaultProblem(data, model)
	applyOptions(p, options...)

	// Can't use type-assertions in structs so we wrap in any()
	copier, isCopier := any(model).(CopyableModel[R, M])
	if !isCopier && !p.numberOfWorkersSet {
		// Without Copy() the model can't be shared between workers
		p.numberOfWorkers = 1
	}

	if err := p.validateParams(); err != nil {
		return fmt.Errorf("invalid parameters: %w", err)
	}

	if p.chooser == nil {
		// Built after the options so that it uses WithRand's generator
		p.chooser = randomChooser(uint(len(data)), p.minInliers, p.localRand)
	}

	if isCopier {
		return p.modelFit(copier)
	}

	if p.numberOfWorkers > 1 {
		return ErrNoModelCopier
	}

	return p.modelFit(&copyStub[R, M]{model})
}
